package context

import (
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/free5gc/openapi/models"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/pkg/factory"
)

// ErrPFCPOutcomeUnknown marks failures after a rule request may have reached
// the UPF. TS 29.244 V17.10.0, 6.4 does not make a lost response a rejection.
var ErrPFCPOutcomeUnknown = errors.New("PFCP session request outcome is unknown")

// ErrPFCPRequestNotSent identifies a failure before the request was queued.
// It permits another attempt without claiming a remote operation succeeded.
var ErrPFCPRequestNotSent = errors.New("PFCP request was not sent")

type PFCPSessionResponseStatus int

const (
	SessionEstablishSuccess PFCPSessionResponseStatus = iota
	SessionEstablishFailed
	SessionUpdateSuccess
	SessionUpdateFailed
	SessionReleaseSuccess
	SessionReleaseFailed
)

type FSEID struct {
	IP   net.IP
	SEID uint64
}

type PFCPSessionContext struct {
	PDRs       map[uint16]*PDR
	NodeID     pfcptype.NodeID
	UPF        *UPF
	LocalSEID  uint64
	RemoteSEID uint64
	remoteIPv4 net.IP
	remoteIPv6 net.IP
	// TS 29.244 V17.10.0, 6.4: a lost response does not establish the remote
	// outcome. Our policy is to stop new rule requests until session recovery;
	// deletion remains available. Access is serialized with session work.
	RuleStateError error
	// The F-TEIDs that a UPF which allocates them chose, by the CHOOSE ID of
	// the PDRs that asked for them (TS 29.244 5.5.3), or by the ID of the
	// Traffic Endpoint that has it.
	chosenFTEIDs map[uint8]*pfcptype.FTEID
	// The Traffic Endpoints that the UPF created.
	trafficEndpoints map[uint8]bool
}

// The CHOOSE IDs by which the PDRs of the session's tunnel, and of its split
// tunnel over dual connectivity, at a UPF that allocates the F-TEIDs ask for
// one F-TEID in each direction (TS 29.244 5.5.3). At a UPF that supports PDI
// optimization, they are the IDs of the Traffic Endpoints that the PDRs refer
// to instead.
const (
	UplinkChooseID        uint8 = 1
	DownlinkChooseID      uint8 = 2
	SplitUplinkChooseID   uint8 = 3
	SplitDownlinkChooseID uint8 = 4
)

// SetRemoteFSEID retains the addresses from the accepted UP F-SEID independently
// of the received message buffer. They may differ from the Node ID (TS 29.244 5.8.1).
func (session *PFCPSessionContext) SetRemoteFSEID(seid uint64, ipv4, ipv6 net.IP) {
	session.RemoteSEID = seid
	session.remoteIPv4 = slices.Clone(ipv4)
	session.remoteIPv6 = slices.Clone(ipv6)
}

// MatchesReportSource checks the sending UPF's known addresses, not the locally
// allocated UDP source port (TS 29.244 V17.10.0, 4.2.2 and 4.3.2).
func (session *PFCPSessionContext) MatchesReportSource(source net.IP) bool {
	if source.To16() == nil || source.IsUnspecified() {
		return false
	}
	return source.Equal(session.remoteIPv4) || source.Equal(session.remoteIPv6) ||
		session.UPF.MatchesPFCPSource(source)
}

// ForgetRemoteSession clears what belonged to the PFCP session at the UPF: its
// SEID, the F-TEIDs that the UPF chose and its Traffic Endpoints. Recovery or
// confirmed deletion also ends the old request uncertainty (TS 29.244
// V17.10.0, 6.3.4.2-3); it does not confirm any pending rule operation.
func (pfcpSessionContext *PFCPSessionContext) ForgetRemoteSession() {
	pfcpSessionContext.SetRemoteFSEID(0, nil, nil)
	pfcpSessionContext.RuleStateError = nil
	pfcpSessionContext.chosenFTEIDs = nil
	pfcpSessionContext.trafficEndpoints = nil
}

// ForgetSplitFTEIDs forgets the F-TEIDs that the UPF chose for the split
// tunnel once its PDRs are removed, which frees them (TS 29.244 5.5.3); but
// those of Traffic Endpoints, which stay until they are removed (5.2.1A.2).
func (pfcpSessionContext *PFCPSessionContext) ForgetSplitFTEIDs() {
	for _, id := range []uint8{SplitUplinkChooseID, SplitDownlinkChooseID} {
		if !pfcpSessionContext.trafficEndpoints[id] {
			delete(pfcpSessionContext.chosenFTEIDs, id)
		}
	}
}

// HasTrafficEndpoint reports whether the UPF created the Traffic Endpoint id.
func (pfcpSessionContext *PFCPSessionContext) HasTrafficEndpoint(id uint8) bool {
	return pfcpSessionContext.trafficEndpoints[id]
}

// TrafficEndpointCreated records the Traffic Endpoint id that the UPF created,
// with the F-TEID that it chose for it.
func (pfcpSessionContext *PFCPSessionContext) TrafficEndpointCreated(id uint8, fteid *pfcptype.FTEID) {
	if pfcpSessionContext.trafficEndpoints == nil {
		pfcpSessionContext.trafficEndpoints = make(map[uint8]bool)
	}
	pfcpSessionContext.trafficEndpoints[id] = true
	pfcpSessionContext.SetChosenFTEID(id, fteid)
}

// trafficEndpointFor is the Traffic Endpoint that the PDRs of the session's
// tunnel at upf that ask with chooseID refer to, or 0 when upf does not use
// them: one that allocates the F-TEIDs and supports PDI optimization, where a
// PDR that a later request adds refers to the Traffic Endpoint instead of
// naming an F-TEID (TS 29.244 5.5.1, 5.5.3).
func trafficEndpointFor(upf *UPF, chooseID uint8) uint8 {
	if upf.AllocatesFTEID() && upf.supportsTrafficEndpoints() {
		return chooseID
	}
	return 0
}

// SplitUplinkEndpointToCreate is the PDI of the Traffic Endpoint of the split
// tunnel's uplink, which the establishment of the session at the UPF of N4
// address nodeIP creates, or nil. The PDU Session Resource Setup Request
// carries the Additional UL NG-U UP TNL Information, the UPF end of a split of
// the session, before any split (TS 38.413 9.3.4.1): at the AN UPF of the
// session, when it allocates the F-TEIDs, only a Traffic Endpoint created
// with the session has an F-TEID by then. The split tunnel's uplink PDRs refer
// to it later (TS 29.244 5.2.1A.2, 5.5.3).
func (smContext *SMContext) SplitUplinkEndpointToCreate(nodeIP string) (*PDI, error) {
	if smContext.Tunnel == nil || smContext.PDUAddress == nil {
		return nil, nil
	}
	defaultPath := smContext.Tunnel.DataPathPool.GetDefaultPath()
	if defaultPath == nil || defaultPath.FirstDPNode == nil || defaultPath.FirstDPNode.UPF == nil {
		return nil, nil
	}
	upf := defaultPath.FirstDPNode.UPF
	if upf.NodeID.ResolveNodeIdToIp().String() != nodeIP {
		return nil, nil
	}
	id := trafficEndpointFor(upf, SplitUplinkChooseID)
	if id == 0 {
		return nil, nil
	}
	if sessionContext := smContext.PFCPContext[nodeIP]; sessionContext != nil && sessionContext.HasTrafficEndpoint(id) {
		return nil, nil
	}
	iface := upf.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N3, smContext.Dnn)
	if iface == nil {
		return nil, fmt.Errorf("UPF %s has no N3 interface for DNN %s", nodeIP, smContext.Dnn)
	}
	upIP, err := iface.IP(smContext.SelectedPDUSessionType)
	if err != nil {
		return nil, err
	}
	// The same PDI as the split tunnel's uplink PDR at the AN UPF.
	return &PDI{
		SourceInterface:   pfcptype.SourceInterface{InterfaceValue: pfcptype.SourceInterfaceAccess},
		LocalFTeid:        newLocalFTEID(upf, SplitUplinkChooseID, upIP, 0),
		TrafficEndpointID: id,
		NetworkInstance: &pfcptype.NetworkInstance{
			NetworkInstance: smContext.Dnn,
			FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
		},
		UEIPAddress: &pfcptype.UEIPAddress{
			V4:          true,
			Ipv4Address: smContext.PDUAddress.To4(),
		},
	}, nil
}

// SetChosenFTEID records the F-TEID that the UPF chose for the PDRs that asked
// with chooseID.
func (pfcpSessionContext *PFCPSessionContext) SetChosenFTEID(chooseID uint8, fteid *pfcptype.FTEID) {
	if pfcpSessionContext.chosenFTEIDs == nil {
		pfcpSessionContext.chosenFTEIDs = make(map[uint8]*pfcptype.FTEID)
	}
	pfcpSessionContext.chosenFTEIDs[chooseID] = fteid
}

// NameChosenFTEID gives a PDR to create that asks by a CHOOSE ID the F-TEID
// that the UPF already chose for that CHOOSE ID: one F-TEID for the tunnel.
// One that asks for an F-TEID of its own, with no CHOOSE ID, keeps asking.
func (pfcpSessionContext *PFCPSessionContext) NameChosenFTEID(pdr *PDR) {
	fteid := pdr.PDI.LocalFTeid
	if fteid == nil || !fteid.Ch {
		return
	}
	if chosen := pfcpSessionContext.chosenFTEIDs[fteid.ChooseId]; chosen != nil {
		copied := *chosen
		pdr.PDI.LocalFTeid = &copied
	}
}

// newLocalFTEID is the Local F-TEID of a PDR of the session's tunnel at upf:
// the SMF's own, ip and teid, or, at a UPF that allocates the F-TEIDs (FTUP),
// a request to choose it by chooseID (TS 29.244 5.5.1).
func newLocalFTEID(upf *UPF, chooseID uint8, ip net.IP, teid uint32) *pfcptype.FTEID {
	if upf.AllocatesFTEID() {
		return &pfcptype.FTEID{Ch: true, Chid: true, V4: true, ChooseId: chooseID}
	}
	return &pfcptype.FTEID{V4: true, Ipv4Address: ip, Teid: teid}
}

// FARToSend is the FAR as a request carries it: one whose peer UPF allocates
// the F-TEIDs forwards to the F-TEID that the peer chose, or, until the peer
// has chosen it, buffers.
func (smContext *SMContext) FARToSend(far *FAR) *FAR {
	if far.PeerUPF == nil || far.ForwardingParameters == nil || far.ForwardingParameters.OuterHeaderCreation == nil {
		return far
	}
	chosen := smContext.ChosenFTEID(far.PeerUPF, far.PeerChooseID)
	far.PeerPending = chosen == nil
	if chosen == nil {
		buffering := *far
		buffering.ApplyAction = pfcptype.ApplyAction{Buff: true}
		buffering.ForwardingParameters = nil
		return &buffering
	}
	outerHeaderCreation := far.ForwardingParameters.OuterHeaderCreation
	outerHeaderCreation.Teid, outerHeaderCreation.Ipv4Address = chosen.Teid, chosen.Ipv4Address
	return far
}

// ChosenFTEID is the F-TEID that upf chose for the session's PDRs that asked
// with chooseID, or nil.
func (smContext *SMContext) ChosenFTEID(upf *UPF, chooseID uint8) *pfcptype.FTEID {
	if sessionContext := smContext.PFCPContext[upf.NodeID.ResolveNodeIdToIp().String()]; sessionContext != nil {
		return sessionContext.chosenFTEIDs[chooseID]
	}
	return nil
}

func (pfcpSessionContext *PFCPSessionContext) String() string {
	str := "\n"
	for pdrID, pdr := range pfcpSessionContext.PDRs {
		str += fmt.Sprintln("PDR ID: ", pdrID)
		str += fmt.Sprintf("PDR: %v\n", pdr)
	}

	str += fmt.Sprintln("Node ID: ", pfcpSessionContext.NodeID.ResolveNodeIdToIp().String())
	str += fmt.Sprintln("LocalSEID: ", pfcpSessionContext.LocalSEID)
	str += fmt.Sprintln("RemoteSEID: ", pfcpSessionContext.RemoteSEID)
	str += "\n"

	return str
}

func (pfcpSessionResponseStatus PFCPSessionResponseStatus) String() string {
	switch pfcpSessionResponseStatus {
	case SessionUpdateSuccess:
		return "SessionUpdateSuccess"
	case SessionUpdateFailed:
		return "SessionUpdateFailed"
	case SessionReleaseSuccess:
		return "SessionReleaseSuccess"
	case SessionReleaseFailed:
		return "SessionReleaseFailed"
	default:
		return "Unknown PFCP Session Response Status"
	}
}

func (smContext *SMContext) GetPFCPSessionByLocalSEID(seid uint64) *PFCPSessionContext {
	for _, pfcpCtx := range smContext.PFCPContext {
		if pfcpCtx != nil && pfcpCtx.LocalSEID == seid {
			return pfcpCtx
		}
	}

	return nil
}

func (smContext *SMContext) AllocateLocalSEIDForUPPath(path UPPath) {
	for _, upNode := range path {
		NodeIDtoIP := upNode.NodeID.ResolveNodeIdToIp().String()
		if _, exist := smContext.PFCPContext[NodeIDtoIP]; !exist {
			allocatedSEID := AllocateLocalSEID()

			smContext.PFCPContext[NodeIDtoIP] = &PFCPSessionContext{
				PDRs:      make(map[uint16]*PDR),
				NodeID:    upNode.NodeID,
				UPF:       upNode.UPF,
				LocalSEID: allocatedSEID,
			}

			seidSMContextMap.Store(allocatedSEID, smContext)
		}
	}
}

func (smContext *SMContext) AllocateLocalSEIDForDataPath(dataPath *DataPath) {
	logger.PduSessLog.Traceln("In AllocateLocalSEIDForDataPath")
	for node := dataPath.FirstDPNode; node != nil; node = node.Next() {
		NodeIDtoIP := node.UPF.NodeID.ResolveNodeIdToIp().String()
		logger.PduSessLog.Traceln("NodeIDtoIP: ", NodeIDtoIP)
		if _, exist := smContext.PFCPContext[NodeIDtoIP]; !exist {
			allocatedSEID := AllocateLocalSEID()
			smContext.PFCPContext[NodeIDtoIP] = &PFCPSessionContext{
				PDRs:      make(map[uint16]*PDR),
				NodeID:    node.UPF.NodeID,
				UPF:       node.UPF,
				LocalSEID: allocatedSEID,
			}

			seidSMContextMap.Store(allocatedSEID, smContext)
		}
	}
}

func (smContext *SMContext) PutPDRtoPFCPSession(nodeID pfcptype.NodeID, pdr *PDR) error {
	NodeIDtoIP := nodeID.ResolveNodeIdToIp().String()
	if pfcpSessCtx, exist := smContext.PFCPContext[NodeIDtoIP]; exist {
		smContext.Log.Tracef("PutPDRtoPFCPSession [%+v]", pdr)
		pfcpSessCtx.PDRs[pdr.PDRID] = pdr
	} else {
		return fmt.Errorf("can't find PFCPContext[%s] to put PDR(%d)", NodeIDtoIP, pdr.PDRID)
	}
	return nil
}

func (smContext *SMContext) RemovePDRfromPFCPSession(nodeID pfcptype.NodeID, pdr *PDR) {
	NodeIDtoIP := nodeID.ResolveNodeIdToIp().String()
	pfcpSessCtx := smContext.PFCPContext[NodeIDtoIP]
	delete(pfcpSessCtx.PDRs, pdr.PDRID)
}
