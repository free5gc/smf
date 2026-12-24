package context

import (
	"fmt"
	"strconv"

	"github.com/google/uuid"

	"github.com/free5gc/openapi/models"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/internal/util"
	"github.com/free5gc/smf/pkg/factory"
)

// Refer to TS 23.501 Table 5.7.4-1, resource types GBR and Delay-critical GBR.
//
// The values are not contiguous and the set has grown across releases, so the standardized GBR
// 5QIs are enumerated rather than range-checked. A 5QI may also be non-standardized, in which
// case the resource type is not derivable from the value, so this stays a list of known
// standardized GBR values rather than an inference.
var standardGbr5QIs = map[int32]struct{}{
	// GBR
	1:  {},
	2:  {},
	3:  {},
	4:  {},
	65: {},
	66: {},
	67: {},
	71: {},
	72: {},
	73: {},
	74: {},
	75: {},
	76: {},
	// Delay-critical GBR
	82: {},
	83: {},
	84: {},
	85: {},
	86: {},
	87: {},
	88: {},
	89: {},
	90: {},
}

// GTPTunnel represents the GTP tunnel information
type GTPTunnel struct {
	SrcEndPoint  *DataPathNode
	DestEndPoint *DataPathNode

	TEID uint32
	PDR  *PDR
	// Additional filters share this tunnel's forwarding and QoS rules.
	AdditionalPDRs []*PDR
	RetiringPDRs   []*PDR
}

type DataPathNode struct {
	UPF *UPF
	// DataPathToAN *DataPathDownLink
	// DataPathToDN map[string]*DataPathUpLink //uuid to DataPathLink

	UpLinkTunnel   *GTPTunnel
	DownLinkTunnel *GTPTunnel
	// for UE Routing Topology
	// for special case:
	// branching & leafnode

	// InUse                bool
	IsBranchingPoint bool
	// DLDataPathLinkForPSA *DataPathUpLink
	// BPUpLinkPDRs         map[string]*DataPathDownLink // uuid to UpLink
}

type DataPath struct {
	PathID int64
	// meta data
	Activated         bool
	IsDefaultPath     bool
	GBRFlow           bool
	Destination       Destination
	HasBranchingPoint bool
	// Data Path Double Link List
	FirstDPNode *DataPathNode
}

type DataPathPool map[int64]*DataPath

type Destination struct {
	DestinationIP   string
	DestinationPort string
	Url             string
}

func NewDataPathNode() *DataPathNode {
	node := &DataPathNode{
		UpLinkTunnel:   &GTPTunnel{},
		DownLinkTunnel: &GTPTunnel{},
	}
	return node
}

func NewDataPath() *DataPath {
	dataPath := &DataPath{
		Destination: Destination{
			DestinationIP:   "",
			DestinationPort: "",
			Url:             "",
		},
	}

	return dataPath
}

func NewDataPathPool() DataPathPool {
	pool := make(map[int64]*DataPath)
	return pool
}

func (node *DataPathNode) AddNext(next *DataPathNode) {
	node.DownLinkTunnel.SrcEndPoint = next
}

func (node *DataPathNode) AddPrev(prev *DataPathNode) {
	node.UpLinkTunnel.SrcEndPoint = prev
}

func (node *DataPathNode) Next() *DataPathNode {
	if node.DownLinkTunnel == nil {
		return nil
	}
	next := node.DownLinkTunnel.SrcEndPoint
	return next
}

func (node *DataPathNode) Prev() *DataPathNode {
	if node.UpLinkTunnel == nil {
		return nil
	}
	prev := node.UpLinkTunnel.SrcEndPoint
	return prev
}

func (node *DataPathNode) ActivateUpLinkTunnel(smContext *SMContext) error {
	logger.CtxLog.Traceln("In ActivateUpLinkTunnel")

	var err error
	node.UpLinkTunnel.SrcEndPoint = node.Prev()
	node.UpLinkTunnel.DestEndPoint = node

	destUPF := node.UPF
	if node.UpLinkTunnel.PDR, err = destUPF.AddPDR(); err != nil {
		logger.CtxLog.Errorln("In ActivateUpLinkTunnel UPF IP: ", node.UPF.NodeID.ResolveNodeIdToIp().String())
		logger.CtxLog.Errorln("Allocate PDR Error: ", err)
		return fmt.Errorf("add PDR failed: %s", err)
	}

	if err = smContext.PutPDRtoPFCPSession(destUPF.NodeID, node.UpLinkTunnel.PDR); err != nil {
		logger.CtxLog.Errorln("put PDR Error: ", err)
		return err
	}

	node.UpLinkTunnel.TEID = smContext.LocalULTeid

	return nil
}

func (node *DataPathNode) ActivateUpLinkDcTunnel(smContext *SMContext) error {
	logger.CtxLog.Traceln("In ActivateUpLinkDctunnel")

	var err error
	node.UpLinkTunnel.SrcEndPoint = node.Prev()
	node.UpLinkTunnel.DestEndPoint = node

	destUPF := node.UPF
	if node.UpLinkTunnel.PDR, err = destUPF.AddPDR(); err != nil {
		logger.CtxLog.Errorln("In ActivateUpLinkDctunnel UPF IP: ", node.UPF.NodeID.ResolveNodeIdToIp().String())
		logger.CtxLog.Errorln("Allocate PDR Error: ", err)
		return fmt.Errorf("add PDR failed: %s", err)
	}

	if err = smContext.PutPDRtoPFCPSession(destUPF.NodeID, node.UpLinkTunnel.PDR); err != nil {
		logger.CtxLog.Errorln("put PDR Error: ", err)
		return err
	}

	node.UpLinkTunnel.TEID = smContext.LocalULTeidForSplitPDUSession

	return nil
}

func (node *DataPathNode) ActivateDownLinkTunnel(smContext *SMContext) error {
	logger.CtxLog.Traceln("In ActivateDownLinkTunnel")

	var err error
	node.DownLinkTunnel.SrcEndPoint = node.Next()
	node.DownLinkTunnel.DestEndPoint = node

	destUPF := node.UPF
	if node.DownLinkTunnel.PDR, err = destUPF.AddPDR(); err != nil {
		logger.CtxLog.Errorln("In ActivateDownLinkTunnel UPF IP: ", node.UPF.NodeID.ResolveNodeIdToIp().String())
		logger.CtxLog.Errorln("Allocate PDR Error: ", err)
		return fmt.Errorf("add PDR failed: %s", err)
	}

	if err = smContext.PutPDRtoPFCPSession(destUPF.NodeID, node.DownLinkTunnel.PDR); err != nil {
		logger.CtxLog.Errorln("put PDR Error: ", err)
		return err
	}

	node.DownLinkTunnel.TEID = smContext.LocalDLTeid

	return nil
}

func (node *DataPathNode) ActivateDownLinkDcTunnel(smContext *SMContext) error {
	logger.CtxLog.Traceln("In ActivateDownLinkDctunnel")

	var err error
	node.DownLinkTunnel.SrcEndPoint = node.Next()
	node.DownLinkTunnel.DestEndPoint = node

	destUPF := node.UPF
	if node.DownLinkTunnel.PDR, err = destUPF.AddPDR(); err != nil {
		logger.CtxLog.Errorln("In ActivateDownLinkDctunnel UPF IP: ", node.UPF.NodeID.ResolveNodeIdToIp().String())
		logger.CtxLog.Errorln("Allocate PDR Error: ", err)
		return fmt.Errorf("add PDR failed: %s", err)
	}

	if err = smContext.PutPDRtoPFCPSession(destUPF.NodeID, node.DownLinkTunnel.PDR); err != nil {
		logger.CtxLog.Errorln("put PDR Error: ", err)
		return err
	}

	node.DownLinkTunnel.TEID = smContext.LocalDLTeidForSplitPDUSession

	return nil
}

func (node *DataPathNode) DeactivateUpLinkTunnel(smContext *SMContext) {
	node.UpLinkTunnel.releaseAdditionalPDRs(smContext, node.UPF)
	if pdr := node.UpLinkTunnel.PDR; pdr != nil {
		upfId := node.UPF.UUID()
		smContext.RemovePDRfromPFCPSession(node.UPF.NodeID, pdr)
		err := node.UPF.RemovePDR(pdr)
		if err != nil {
			logger.CtxLog.Warnln("Deactivated UpLinkTunnel", err)
		}

		if far := pdr.FAR; far != nil {
			err = node.UPF.RemoveFAR(far)
			if err != nil {
				logger.CtxLog.Warnln("Deactivated UpLinkTunnel", err)
			}

			bar := far.BAR
			if bar != nil {
				err = node.UPF.RemoveBAR(bar)
				if err != nil {
					logger.CtxLog.Warnln("Deactivated UpLinkTunnel", err)
				}
			}
		}
		if qerList := pdr.QER; qerList != nil {
			for _, qer := range qerList {
				if qer != nil {
					err = smContext.releaseQER(node.UPF, qer)
					if err != nil {
						logger.CtxLog.Warnln("Deactivated UpLinkTunnel", err)
					}
				}
			}
		}
		// Free URRs whose ref count reached 0 (RULE_REMOVE) from UPF pool
		for _, urr := range pdr.URR {
			if smContext.GetUrrState(upfId, urr.URRID) == RULE_REMOVE {
				if err2 := node.UPF.RemoveURR(urr); err2 != nil {
					logger.CtxLog.Warnln("Deactivated UpLinkTunnel RemoveURR", err2)
				}
				smContext.DeleteFromUrrTable(upfId, urr.URRID)
				logger.PduSessLog.Infof("[DeactivateUpLinkTunnel] UPF=%s URR[%d] freed from pool", upfId, urr.URRID)
			}
		}
	}
}

func (node *DataPathNode) DeactivateUpLinkDcTunnel(smContext *SMContext) {
	node.UpLinkTunnel.releaseAdditionalPDRs(smContext, node.UPF)
	if pdr := node.UpLinkTunnel.PDR; pdr != nil {
		upfId := node.UPF.UUID()
		smContext.RemovePDRfromPFCPSession(node.UPF.NodeID, pdr)
		err := node.UPF.RemovePDR(pdr)
		if err != nil {
			logger.CtxLog.Warnln("Deactivated UpLinkDctunnel", err)
		}

		if far := pdr.FAR; far != nil {
			err = node.UPF.RemoveFAR(far)
			if err != nil {
				logger.CtxLog.Warnln("Deactivated UpLinkDctunnel", err)
			}

			bar := far.BAR
			if bar != nil {
				err = node.UPF.RemoveBAR(bar)
				if err != nil {
					logger.CtxLog.Warnln("Deactivated UpLinkDctunnel", err)
				}
			}
		}
		if qerList := pdr.QER; qerList != nil {
			for _, qer := range qerList {
				if qer != nil {
					err = smContext.releaseQER(node.UPF, qer)
					if err != nil {
						logger.CtxLog.Warnln("Deactivated UpLinkDctunnel", err)
					}
				}
			}
		}
		// Free URRs whose ref count reached 0 (RULE_REMOVE) from UPF pool
		for _, urr := range pdr.URR {
			if smContext.GetUrrState(upfId, urr.URRID) == RULE_REMOVE {
				if err2 := node.UPF.RemoveURR(urr); err2 != nil {
					logger.CtxLog.Warnln("Deactivated UpLinkDcTunnel RemoveURR", err2)
				}
				smContext.DeleteFromUrrTable(upfId, urr.URRID)
				logger.PduSessLog.Infof("[DeactivateUpLinkDcTunnel] UPF=%s URR[%d] freed from pool", upfId, urr.URRID)
			}
		}
	}
}

func (node *DataPathNode) DeactivateDownLinkTunnel(smContext *SMContext) {
	node.DownLinkTunnel.releaseAdditionalPDRs(smContext, node.UPF)
	if pdr := node.DownLinkTunnel.PDR; pdr != nil {
		upfId := node.UPF.UUID()
		smContext.RemovePDRfromPFCPSession(node.UPF.NodeID, pdr)
		err := node.UPF.RemovePDR(pdr)
		if err != nil {
			logger.CtxLog.Warnln("Deactivated DownLinkTunnel", err)
		}

		if far := pdr.FAR; far != nil {
			err = node.UPF.RemoveFAR(far)
			if err != nil {
				logger.CtxLog.Warnln("Deactivated DownLinkTunnel", err)
			}

			bar := far.BAR
			if bar != nil {
				err = node.UPF.RemoveBAR(bar)
				if err != nil {
					logger.CtxLog.Warnln("Deactivated DownLinkTunnel", err)
				}
			}
		}
		if qerList := pdr.QER; qerList != nil {
			for _, qer := range qerList {
				if qer != nil {
					err = smContext.releaseQER(node.UPF, qer)
					if err != nil {
						logger.CtxLog.Warnln("Deactivated DownLinkTunnel", err)
					}
				}
			}
		}
		// Free URRs whose ref count reached 0 (RULE_REMOVE) from UPF pool
		for _, urr := range pdr.URR {
			if smContext.GetUrrState(upfId, urr.URRID) == RULE_REMOVE {
				if err2 := node.UPF.RemoveURR(urr); err2 != nil {
					logger.CtxLog.Warnln("Deactivated DownLinkTunnel RemoveURR", err2)
				}
				smContext.DeleteFromUrrTable(upfId, urr.URRID)
				logger.PduSessLog.Tracef("[DeactivateDownLinkTunnel] UPF=%s URR[%d] freed from pool", upfId, urr.URRID)
			}
		}
	}
}

func (node *DataPathNode) DeactivateDownLinkDcTunnel(smContext *SMContext) {
	node.DownLinkTunnel.releaseAdditionalPDRs(smContext, node.UPF)
	if pdr := node.DownLinkTunnel.PDR; pdr != nil {
		upfId := node.UPF.UUID()
		smContext.RemovePDRfromPFCPSession(node.UPF.NodeID, pdr)
		err := node.UPF.RemovePDR(pdr)
		if err != nil {
			logger.CtxLog.Warnln("Deactivated DownLinkDctunnel", err)
		}

		if far := pdr.FAR; far != nil {
			err = node.UPF.RemoveFAR(far)
			if err != nil {
				logger.CtxLog.Warnln("Deactivated DownLinkDctunnel", err)
			}

			bar := far.BAR
			if bar != nil {
				err = node.UPF.RemoveBAR(bar)
				if err != nil {
					logger.CtxLog.Warnln("Deactivated DownLinkDctunnel", err)
				}
			}
		}
		if qerList := pdr.QER; qerList != nil {
			for _, qer := range qerList {
				if qer != nil {
					err = smContext.releaseQER(node.UPF, qer)
					if err != nil {
						logger.CtxLog.Warnln("Deactivated DownLinkDctunnel", err)
					}
				}
			}
		}
		// Free URRs whose ref count reached 0 (RULE_REMOVE) from UPF pool
		for _, urr := range pdr.URR {
			if smContext.GetUrrState(upfId, urr.URRID) == RULE_REMOVE {
				if err2 := node.UPF.RemoveURR(urr); err2 != nil {
					logger.CtxLog.Warnln("Deactivated DownLinkDcTunnel RemoveURR", err2)
				}
				smContext.DeleteFromUrrTable(upfId, urr.URRID)
				logger.PduSessLog.Infof("[DeactivateDownLinkDcTunnel] UPF=%s URR[%d] freed from pool", upfId, urr.URRID)
			}
		}
	}
}

func (node *DataPathNode) GetUPFID() (id string, err error) {
	node_ip := node.GetNodeIP()
	var exist bool

	if id, exist = smfContext.UserPlaneInformation.UPFsIPtoID[node_ip]; !exist {
		err = fmt.Errorf("UPNode IP %s doesn't exist in smfcfg.yaml", node_ip)
		return "", err
	}

	return id, nil
}

func (node *DataPathNode) GetNodeIP() (ip string) {
	ip = node.UPF.NodeID.ResolveNodeIdToIp().String()
	return
}

func (node *DataPathNode) IsANUPF() bool {
	if node.Prev() == nil {
		return true
	} else {
		return false
	}
}

func (node *DataPathNode) IsAnchorUPF() bool {
	if node.Next() == nil {
		return true
	} else {
		return false
	}
}

func (node *DataPathNode) GetUpLinkPDR() (pdr *PDR) {
	return node.UpLinkTunnel.PDR
}

func (node *DataPathNode) GetUpLinkFAR() (far *FAR) {
	return node.UpLinkTunnel.PDR.FAR
}

func (dataPathPool DataPathPool) GetDefaultPath() *DataPath {
	for _, path := range dataPathPool {
		if path.IsDefaultPath {
			return path
		}
	}
	return nil
}

func (dataPathPool DataPathPool) ResetDefaultPath() error {
	for _, path := range dataPathPool {
		path.IsDefaultPath = false
	}

	return nil
}

func (dataPath *DataPath) String() string {
	firstDPNode := dataPath.FirstDPNode

	var str string

	str += "DataPath Meta Information\n"
	str += "Activated: " + strconv.FormatBool(dataPath.Activated) + "\n"
	str += "IsDefault Path: " + strconv.FormatBool(dataPath.IsDefaultPath) + "\n"
	str += "Has Braching Point: " + strconv.FormatBool(dataPath.HasBranchingPoint) + "\n"
	str += "Destination IP: " + dataPath.Destination.DestinationIP + "\n"
	str += "Destination Port: " + dataPath.Destination.DestinationPort + "\n"

	str += "DataPath Routing Information\n"
	index := 1
	for curDPNode := firstDPNode; curDPNode != nil; curDPNode = curDPNode.Next() {
		str += strconv.Itoa(index) + "th Node in the Path\n"
		str += "Current UPF IP: " + curDPNode.GetNodeIP() + "\n"
		str += "Current UPF ID: " + curDPNode.UPF.GetUPFID() + "\n"
		if curDPNode.Prev() != nil {
			str += "Previous UPF IP: " + curDPNode.Prev().GetNodeIP() + "\n"
			str += "Previous UPF ID: " + curDPNode.Prev().UPF.GetUPFID() + "\n"
		} else {
			str += "Previous UPF IP: None\n"
		}

		if curDPNode.Next() != nil {
			str += "Next UPF IP: " + curDPNode.Next().GetNodeIP() + "\n"
			str += "Next UPF ID: " + curDPNode.Next().UPF.GetUPFID() + "\n"
		} else {
			str += "Next UPF IP: None\n"
		}

		index++
	}

	return str
}

func (node DataPathNode) addUrrToNode(smContext *SMContext, urrId uint32, isMeasurePkt, isMeasureBeforeQos bool) {
	currentUUID := node.UPF.UUID()
	urr := smContext.GetUrrRule(currentUUID, urrId)

	if urr == nil {
		var err error
		if urr, err = node.UPF.AddURR(urrId,
			NewMeasureInformation(isMeasurePkt, isMeasureBeforeQos),
			NewMeasurementPeriod(smContext.UrrReportTime),
			NewVolumeThreshold(smContext.UrrReportThreshold)); err != nil {
			logger.PduSessLog.Errorln("new URR failed")
			return
		}
		urr = smContext.RegisterUrr(currentUUID, urr)
		logger.PduSessLog.Tracef("New add URR %d for UPF %s ", urrId, node.UPF.NodeID.ResolveNodeIdToIp().String())
	}

	if urr != nil {
		if node.UpLinkTunnel != nil && node.UpLinkTunnel.PDR != nil {
			smContext.PDRAppendURRs(currentUUID, node.UpLinkTunnel.PDR, []*URR{urr})
		}
		if node.DownLinkTunnel != nil && node.DownLinkTunnel.PDR != nil {
			smContext.PDRAppendURRs(currentUUID, node.DownLinkTunnel.PDR, []*URR{urr})
		}
	}
}

// Add reserve urr to datapath UPF
func (datapath *DataPath) addUrrToPath(smContext *SMContext) {
	if smContext.UrrReportTime == 0 && smContext.UrrReportThreshold == 0 {
		logger.PduSessLog.Errorln("URR Report time and threshold is 0")
		return
	}

	for curDataPathNode := datapath.FirstDPNode; curDataPathNode != nil; curDataPathNode = curDataPathNode.Next() {
		var MBQEUrrId uint32
		var MAQEUrrId uint32

		if curDataPathNode.IsANUPF() {
			if curDataPathNode.Next() == nil {
				MBQEUrrId = smContext.UrrIdMap[N3N6_MBQE_URR]
				MAQEUrrId = smContext.UrrIdMap[N3N6_MAQE_URR]
			} else {
				MBQEUrrId = smContext.UrrIdMap[N3N9_MBQE_URR]
				MAQEUrrId = smContext.UrrIdMap[N3N9_MAQE_URR]
			}
		} else {
			MBQEUrrId = smContext.UrrIdMap[N9N6_MBQE_URR]
			MAQEUrrId = smContext.UrrIdMap[N9N6_MAQE_URR]
		}

		curDataPathNode.addUrrToNode(smContext, MBQEUrrId, true, true)
		curDataPathNode.addUrrToNode(smContext, MAQEUrrId, true, false)
	}
}

// forwardToChosenFTEID makes far, whose Outer Header Creation is a tunnel of
// peer, forward to the F-TEID that peer chooses for chooseID when it
// allocates the F-TEIDs.
func (far *FAR) forwardToChosenFTEID(peer *UPF, chooseID uint8) {
	far.PeerUPF, far.PeerChooseID = nil, 0
	if peer.AllocatesFTEID() {
		far.PeerUPF, far.PeerChooseID = peer, chooseID
	}
}

func (dataPath *DataPath) ActivateTunnelAndPDR(
	smContext *SMContext, precedence uint32, bindings ...PathQoSBinding,
) error {
	if len(bindings) == 0 {
		return fmt.Errorf("missing path QoS binding")
	}
	for _, binding := range bindings {
		if err := validateQosFlowBinding(smContext, binding.QFI, binding.QosData); err != nil {
			return err
		}
		if len(binding.FlowInfos) != 0 {
			if _, _, err := directionalSDFFilters(binding.FlowInfos); err != nil {
				return err
			}
		}
	}
	dataPath.GBRFlow = len(bindings) == 1 && bindings[0].QFI != smContext.SelectedSessionRule().DefQosQFI &&
		isGBRFlow(bindings[0].QosData)
	smContext.AllocateLocalSEIDForDataPath(dataPath)

	firstDPNode := dataPath.FirstDPNode
	logger.PduSessLog.Traceln("In ActivateTunnelAndPDR")
	logger.PduSessLog.Traceln(dataPath.String())
	// Activate Tunnels
	for node := firstDPNode; node != nil; node = node.Next() {
		logger.PduSessLog.Traceln("Current DP Node IP: ", node.UPF.NodeID.ResolveNodeIdToIp().String())
		if err := node.ActivateUpLinkTunnel(smContext); err != nil {
			logger.CtxLog.Warnln(err)
			return err
		}
		if err := node.ActivateDownLinkTunnel(smContext); err != nil {
			logger.CtxLog.Warnln(err)
			return err
		}
	}

	// Note: This should be after Activate Tunnels
	if smContext.UrrReportTime != 0 || smContext.UrrReportThreshold != 0 {
		dataPath.addUrrToPath(smContext)
		logger.PduSessLog.Tracef("Create URR: UrrReportTime [%v],  UrrReportThreshold: [%v]",
			smContext.UrrReportTime, smContext.UrrReportThreshold)
	} else {
		logger.PduSessLog.Warn("No Create URR")
	}

	sessionRule := smContext.SelectedSessionRule()

	// Activate PDR
	for curDataPathNode := firstDPNode; curDataPathNode != nil; curDataPathNode = curDataPathNode.Next() {
		var ambrQER *QER
		currentUUID := curDataPathNode.UPF.uuid
		if _, okCurrentId := smContext.AMBRQerMap[currentUUID]; !okCurrentId {
			if newQER, err := curDataPathNode.UPF.AddQER(); err != nil {
				logger.PduSessLog.Errorln("new QER failed")
				return err
			} else {
				var bitRateKbpsULMBR uint64
				var bitRateKbpsDLMBR uint64
				var bitRateConvertErr error
				bitRateKbpsULMBR, bitRateConvertErr = util.BitRateTokbps(sessionRule.AuthSessAmbr.Uplink)
				if bitRateConvertErr != nil {
					logger.PduSessLog.Errorln("Cannot get the unit of ULMBR, please check the settings in web console")
					return bitRateConvertErr
				}
				bitRateKbpsDLMBR, bitRateConvertErr = util.BitRateTokbps(sessionRule.AuthSessAmbr.Downlink)
				if bitRateConvertErr != nil {
					logger.PduSessLog.Errorln("Cannot get the unit of DLMBR, please check the settings in web console")
					return bitRateConvertErr
				}
				// Session-AMBR is shared across non-GBR flows; it does not select a QFI.
				newQER.GateStatus = &pfcptype.GateStatus{
					ULGate: pfcptype.GateOpen,
					DLGate: pfcptype.GateOpen,
				}
				newQER.MBR = &pfcptype.MBR{
					ULMBR: bitRateKbpsULMBR,
					DLMBR: bitRateKbpsDLMBR,
				}
				ambrQER = newQER
			}
			smContext.AMBRQerMap[currentUUID] = ambrQER.QERID
		}

		logger.CtxLog.Traceln("Calculate ", curDataPathNode.UPF.PFCPAddr().String())
		curULTunnel := curDataPathNode.UpLinkTunnel
		curDLTunnel := curDataPathNode.DownLinkTunnel

		// Setup UpLink PDR
		if curULTunnel != nil {
			ULPDR := curULTunnel.PDR
			ULDestUPF := curULTunnel.DestEndPoint.UPF

			ULPDR.Precedence = precedence

			var iface *UPFInterfaceInfo
			if curDataPathNode.IsANUPF() {
				iface = ULDestUPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N3, smContext.Dnn)
			} else {
				iface = ULDestUPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N9, smContext.Dnn)
			}

			if iface == nil {
				logger.CtxLog.Errorln("Can not get interface")
				return fmt.Errorf("UPF %s has no required interface", curDataPathNode.GetNodeIP())
			}

			if upIP, err := iface.IP(smContext.SelectedPDUSessionType); err != nil {
				logger.CtxLog.Errorln("ActivateTunnelAndPDR failed", err)
				return err
			} else {
				ULPDR.PDI = PDI{
					SourceInterface:   pfcptype.SourceInterface{InterfaceValue: pfcptype.SourceInterfaceAccess},
					LocalFTeid:        newLocalFTEID(ULDestUPF, UplinkChooseID, upIP, curULTunnel.TEID),
					TrafficEndpointID: trafficEndpointFor(ULDestUPF, UplinkChooseID),
					NetworkInstance: &pfcptype.NetworkInstance{
						NetworkInstance: smContext.Dnn,
						FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
					},
					UEIPAddress: &pfcptype.UEIPAddress{
						V4:          true,
						Ipv4Address: smContext.PDUAddress.To4(),
					},
				}
			}

			ULPDR.OuterHeaderRemoval = &pfcptype.OuterHeaderRemoval{
				OuterHeaderRemovalDescription: pfcptype.OuterHeaderRemovalGtpUUdpIpv4,
			}

			ULFAR := ULPDR.FAR
			// If the flow is disable, the tunnel and the session rules will not be created

			ULFAR.ApplyAction = pfcptype.ApplyAction{
				Buff: false,
				Drop: false,
				Dupl: false,
				Forw: true,
				Nocp: false,
			}

			ULFAR.ForwardingParameters = &ForwardingParameters{
				DestinationInterface: pfcptype.DestinationInterface{
					InterfaceValue: pfcptype.DestinationInterfaceCore,
				},
				NetworkInstance: &pfcptype.NetworkInstance{
					NetworkInstance: smContext.Dnn,
					FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
				},
			}

			if nextULDest := curDataPathNode.Next(); nextULDest != nil {
				nextULTunnel := nextULDest.UpLinkTunnel
				iface = nextULTunnel.DestEndPoint.UPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N9, smContext.Dnn)

				if upIP, err := iface.IP(smContext.SelectedPDUSessionType); err != nil {
					logger.CtxLog.Errorln("ActivateTunnelAndPDR failed", err)
					return err
				} else {
					ULFAR.ForwardingParameters.OuterHeaderCreation = &pfcptype.OuterHeaderCreation{
						OuterHeaderCreationDescription: pfcptype.OuterHeaderCreationGtpUUdpIpv4,
						Ipv4Address:                    upIP,
						Teid:                           nextULTunnel.TEID,
					}
					ULFAR.forwardToChosenFTEID(nextULTunnel.DestEndPoint.UPF, UplinkChooseID)
				}
			}
		}

		// Setup DownLink
		if curDLTunnel != nil {
			var iface *UPFInterfaceInfo
			DLPDR := curDLTunnel.PDR
			DLDestUPF := curDLTunnel.DestEndPoint.UPF

			DLPDR.Precedence = precedence

			if curDataPathNode.IsAnchorUPF() {
				DLPDR.PDI = PDI{
					SourceInterface: pfcptype.SourceInterface{
						InterfaceValue: pfcptype.SourceInterfaceCore,
					},
					NetworkInstance: &pfcptype.NetworkInstance{
						NetworkInstance: smContext.Dnn,
						FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
					},
					UEIPAddress: &pfcptype.UEIPAddress{
						V4:          true,
						Sd:          true,
						Ipv4Address: smContext.PDUAddress.To4(),
					},
				}
			} else {
				DLPDR.OuterHeaderRemoval = &pfcptype.OuterHeaderRemoval{
					OuterHeaderRemovalDescription: pfcptype.OuterHeaderRemovalGtpUUdpIpv4,
				}

				iface = DLDestUPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N9, smContext.Dnn)
				if upIP, err := iface.IP(smContext.SelectedPDUSessionType); err != nil {
					logger.CtxLog.Errorln("ActivateTunnelAndPDR failed", err)
					return err
				} else {
					DLPDR.PDI = PDI{
						SourceInterface:   pfcptype.SourceInterface{InterfaceValue: pfcptype.SourceInterfaceCore},
						LocalFTeid:        newLocalFTEID(DLDestUPF, DownlinkChooseID, upIP, curDLTunnel.TEID),
						TrafficEndpointID: trafficEndpointFor(DLDestUPF, DownlinkChooseID),
						NetworkInstance: &pfcptype.NetworkInstance{
							NetworkInstance: smContext.Dnn,
							FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
						},
						UEIPAddress: &pfcptype.UEIPAddress{
							V4:          true,
							Sd:          true,
							Ipv4Address: smContext.PDUAddress.To4(),
						},
					}
				}
			}

			DLFAR := DLPDR.FAR

			logger.PduSessLog.Traceln("Current DP Node IP: ", curDataPathNode.UPF.NodeID.ResolveNodeIdToIp().String())
			logger.PduSessLog.Traceln("Before DLPDR OuterHeaderCreation")
			if nextDLDest := curDataPathNode.Prev(); nextDLDest != nil {
				logger.PduSessLog.Traceln("In DLPDR OuterHeaderCreation")
				nextDLTunnel := nextDLDest.DownLinkTunnel
				// If the flow is disable, the tunnel and the session rules will not be created

				DLFAR.ApplyAction = pfcptype.ApplyAction{
					Buff: false,
					Drop: false,
					Dupl: false,
					Forw: true,
					Nocp: false,
				}

				iface = nextDLDest.UPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N9, smContext.Dnn)

				if upIP, err := iface.IP(smContext.SelectedPDUSessionType); err != nil {
					logger.CtxLog.Errorln("ActivateTunnelAndPDR failed", err)
					return err
				} else {
					DLFAR.ForwardingParameters = &ForwardingParameters{
						DestinationInterface: pfcptype.DestinationInterface{InterfaceValue: pfcptype.DestinationInterfaceAccess},
						OuterHeaderCreation: &pfcptype.OuterHeaderCreation{
							OuterHeaderCreationDescription: pfcptype.OuterHeaderCreationGtpUUdpIpv4,
							Ipv4Address:                    upIP,
							Teid:                           nextDLTunnel.TEID,
						},
					}
					DLFAR.forwardToChosenFTEID(nextDLDest.UPF, DownlinkChooseID)
				}
			} else {
				ANUPF := dataPath.FirstDPNode
				DLPDR = ANUPF.DownLinkTunnel.PDR
				DLFAR = DLPDR.FAR
				DLFAR.ForwardingParameters = new(ForwardingParameters)
				DLFAR.ForwardingParameters.DestinationInterface.InterfaceValue = pfcptype.DestinationInterfaceAccess

				if anIP := smContext.Tunnel.ANInformation.IPAddress; anIP != nil {
					DLFAR.ForwardingParameters.NetworkInstance = &pfcptype.NetworkInstance{
						NetworkInstance: smContext.Dnn,
						FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
					}
					DLFAR.ForwardingParameters.OuterHeaderCreation = new(pfcptype.OuterHeaderCreation)

					dlOuterHeaderCreation := DLFAR.ForwardingParameters.OuterHeaderCreation
					dlOuterHeaderCreation.OuterHeaderCreationDescription = pfcptype.OuterHeaderCreationGtpUUdpIpv4
					dlOuterHeaderCreation.Teid = smContext.Tunnel.ANInformation.TEID
					dlOuterHeaderCreation.Ipv4Address = smContext.Tunnel.ANInformation.IPAddress.To4()
				}
				// TS 23.501 5.8.3.2: while the UP connection is deactivated the
				// UPF buffers the session's downlink packets and reports the
				// first one, as the DEACTIVATED update set up for the existing
				// DL FARs. A flow added in that state must not forward to the
				// released AN tunnel; the activation turns it to FORW.
				if smContext.UpCnxState == models.Smf_PDUSess_UpCnxState_DEACTIVATED {
					DLFAR.ApplyAction = pfcptype.ApplyAction{Buff: true, Nocp: true}
				}
			}
		}
	}

	if err := dataPath.applyQoSBindings(smContext, precedence, bindings); err != nil {
		return err
	}
	dataPath.Activated = true
	return nil
}

func (dataPath *DataPath) ActivateDcTunnelAndPDR(
	smContext *SMContext, precedence uint32, bindings ...PathQoSBinding,
) error {
	if len(bindings) == 0 {
		return fmt.Errorf("missing path QoS binding")
	}
	for _, binding := range bindings {
		if err := validateQosFlowBinding(smContext, binding.QFI, binding.QosData); err != nil {
			return err
		}
		if len(binding.FlowInfos) != 0 {
			if _, _, err := directionalSDFFilters(binding.FlowInfos); err != nil {
				return err
			}
		}
	}
	dataPath.GBRFlow = len(bindings) == 1 && bindings[0].QFI != smContext.SelectedSessionRule().DefQosQFI &&
		isGBRFlow(bindings[0].QosData)
	smContext.AllocateLocalSEIDForDataPath(dataPath)

	firstDPNode := dataPath.FirstDPNode
	logger.PduSessLog.Traceln("In ActivateDcTunnelAndPDR")
	logger.PduSessLog.Traceln(dataPath.String())
	// Activate DCTunnels
	for node := firstDPNode; node != nil; node = node.Next() {
		logger.PduSessLog.Traceln("Current DP Node IP: ", node.UPF.NodeID.ResolveNodeIdToIp().String())
		if err := node.ActivateUpLinkDcTunnel(smContext); err != nil {
			logger.PduSessLog.Errorln("ActivateUpLinkDcTunnel failed", err)
			return err
		}
		if err := node.ActivateDownLinkDcTunnel(smContext); err != nil {
			logger.PduSessLog.Errorln("ActivateDownLinkDcTunnel failed", err)
			return err
		}
	}

	// Note: This should be after Activate Tunnels
	if smContext.UrrReportTime != 0 || smContext.UrrReportThreshold != 0 {
		dataPath.addUrrToPath(smContext)
		logger.PduSessLog.Tracef("Create URR: UrrReportTime [%v],  UrrReportThreshold: [%v]",
			smContext.UrrReportTime, smContext.UrrReportThreshold)
	} else {
		logger.PduSessLog.Warn("No Create URR")
	}

	sessionRule := smContext.SelectedSessionRule()

	// Activate PDR
	for curDataPathNode := firstDPNode; curDataPathNode != nil; curDataPathNode = curDataPathNode.Next() {
		var ambrQER *QER
		currentUUID := curDataPathNode.UPF.uuid
		if _, okCurrentId := smContext.AMBRQerMap[currentUUID]; !okCurrentId {
			if newQER, err := curDataPathNode.UPF.AddQER(); err != nil {
				logger.PduSessLog.Errorln("new QER failed")
				return err
			} else {
				var bitRateKbpsULMBR uint64
				var bitRateKbpsDLMBR uint64
				var bitRateConvertErr error
				bitRateKbpsULMBR, bitRateConvertErr = util.BitRateTokbps(sessionRule.AuthSessAmbr.Uplink)
				if bitRateConvertErr != nil {
					logger.PduSessLog.Errorln("Cannot get the unit of ULMBR, please check the settings in web console")
					return bitRateConvertErr
				}
				bitRateKbpsDLMBR, bitRateConvertErr = util.BitRateTokbps(sessionRule.AuthSessAmbr.Downlink)
				if bitRateConvertErr != nil {
					logger.PduSessLog.Errorln("Cannot get the unit of DLMBR, please check the settings in web console")
					return bitRateConvertErr
				}
				// Session-AMBR is shared across non-GBR flows; it does not select a QFI.
				newQER.GateStatus = &pfcptype.GateStatus{
					ULGate: pfcptype.GateOpen,
					DLGate: pfcptype.GateOpen,
				}
				newQER.MBR = &pfcptype.MBR{
					ULMBR: bitRateKbpsULMBR,
					DLMBR: bitRateKbpsDLMBR,
				}
				ambrQER = newQER
			}
			smContext.AMBRQerMap[currentUUID] = ambrQER.QERID
		}

		logger.CtxLog.Traceln("Calculate ", curDataPathNode.UPF.PFCPAddr().String())
		curULTunnel := curDataPathNode.UpLinkTunnel
		curDLTunnel := curDataPathNode.DownLinkTunnel

		// Setup UpLink PDR
		if curULTunnel != nil {
			ULPDR := curULTunnel.PDR
			ULDestUPF := curULTunnel.DestEndPoint.UPF

			ULPDR.Precedence = precedence

			var iface *UPFInterfaceInfo
			if curDataPathNode.IsANUPF() {
				iface = ULDestUPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N3, smContext.Dnn)
			} else {
				iface = ULDestUPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N9, smContext.Dnn)
			}

			if iface == nil {
				logger.CtxLog.Errorln("Can not get interface")
				return fmt.Errorf("UPF %s has no required interface", curDataPathNode.GetNodeIP())
			}

			if upIP, err := iface.IP(smContext.SelectedPDUSessionType); err != nil {
				logger.CtxLog.Errorln("ActivateTunnelAndPDR failed", err)
				return err
			} else {
				ULPDR.PDI = PDI{
					SourceInterface:   pfcptype.SourceInterface{InterfaceValue: pfcptype.SourceInterfaceAccess},
					LocalFTeid:        newLocalFTEID(ULDestUPF, SplitUplinkChooseID, upIP, curULTunnel.TEID),
					TrafficEndpointID: trafficEndpointFor(ULDestUPF, SplitUplinkChooseID),
					NetworkInstance: &pfcptype.NetworkInstance{
						NetworkInstance: smContext.Dnn,
						FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
					},
					UEIPAddress: &pfcptype.UEIPAddress{
						V4:          true,
						Ipv4Address: smContext.PDUAddress.To4(),
					},
				}
			}

			ULPDR.OuterHeaderRemoval = &pfcptype.OuterHeaderRemoval{
				OuterHeaderRemovalDescription: pfcptype.OuterHeaderRemovalGtpUUdpIpv4,
			}

			ULFAR := ULPDR.FAR
			// If the flow is disable, the tunnel and the session rules will not be created

			ULFAR.ApplyAction = pfcptype.ApplyAction{
				Buff: false,
				Drop: false,
				Dupl: false,
				Forw: true,
				Nocp: false,
			}

			ULFAR.ForwardingParameters = &ForwardingParameters{
				DestinationInterface: pfcptype.DestinationInterface{
					InterfaceValue: pfcptype.DestinationInterfaceCore,
				},
				NetworkInstance: &pfcptype.NetworkInstance{
					NetworkInstance: smContext.Dnn,
					FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
				},
			}

			if nextULDest := curDataPathNode.Next(); nextULDest != nil {
				nextULTunnel := nextULDest.UpLinkTunnel
				iface = nextULTunnel.DestEndPoint.UPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N9, smContext.Dnn)

				if upIP, err := iface.IP(smContext.SelectedPDUSessionType); err != nil {
					logger.CtxLog.Errorln("ActivateTunnelAndPDR failed", err)
					return err
				} else {
					ULFAR.ForwardingParameters.OuterHeaderCreation = &pfcptype.OuterHeaderCreation{
						OuterHeaderCreationDescription: pfcptype.OuterHeaderCreationGtpUUdpIpv4,
						Ipv4Address:                    upIP,
						Teid:                           nextULTunnel.TEID,
					}
					ULFAR.forwardToChosenFTEID(nextULTunnel.DestEndPoint.UPF, SplitUplinkChooseID)
				}
			}
		}

		// Setup DownLink
		if curDLTunnel != nil {
			var iface *UPFInterfaceInfo
			DLPDR := curDLTunnel.PDR
			DLDestUPF := curDLTunnel.DestEndPoint.UPF

			DLPDR.Precedence = precedence

			if curDataPathNode.IsAnchorUPF() {
				DLPDR.PDI = PDI{
					SourceInterface: pfcptype.SourceInterface{
						InterfaceValue: pfcptype.SourceInterfaceCore,
					},
					NetworkInstance: &pfcptype.NetworkInstance{
						NetworkInstance: smContext.Dnn,
						FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
					},
					UEIPAddress: &pfcptype.UEIPAddress{
						V4:          true,
						Sd:          true,
						Ipv4Address: smContext.PDUAddress.To4(),
					},
				}
			} else {
				DLPDR.OuterHeaderRemoval = &pfcptype.OuterHeaderRemoval{
					OuterHeaderRemovalDescription: pfcptype.OuterHeaderRemovalGtpUUdpIpv4,
				}

				iface = DLDestUPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N9, smContext.Dnn)
				if upIP, err := iface.IP(smContext.SelectedPDUSessionType); err != nil {
					logger.CtxLog.Errorln("ActivateDcTunnelAndPDR failed", err)
					return err
				} else {
					DLPDR.PDI = PDI{
						SourceInterface:   pfcptype.SourceInterface{InterfaceValue: pfcptype.SourceInterfaceCore},
						LocalFTeid:        newLocalFTEID(DLDestUPF, SplitDownlinkChooseID, upIP, curDLTunnel.TEID),
						TrafficEndpointID: trafficEndpointFor(DLDestUPF, SplitDownlinkChooseID),

						// TODO: Should Uncomment this after FR5GC-1029 is solved
						// UEIPAddress: &pfcptype.UEIPAddress{
						// 	V4:          true,
						// 	Ipv4Address: smContext.PDUAddress.To4(),
						// },
					}
				}
			}

			DLFAR := DLPDR.FAR

			logger.PduSessLog.Traceln("Current DP Node IP: ", curDataPathNode.UPF.NodeID.ResolveNodeIdToIp().String())
			logger.PduSessLog.Traceln("Before DLPDR OuterHeaderCreation")
			if nextDLDest := curDataPathNode.Prev(); nextDLDest != nil {
				logger.PduSessLog.Traceln("In DLPDR OuterHeaderCreation")
				nextDLTunnel := nextDLDest.DownLinkTunnel
				// If the flow is disable, the tunnel and the session rules will not be created

				DLFAR.ApplyAction = pfcptype.ApplyAction{
					Buff: false,
					Drop: false,
					Dupl: false,
					Forw: true,
					Nocp: false,
				}

				iface = nextDLDest.UPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N9, smContext.Dnn)

				if upIP, err := iface.IP(smContext.SelectedPDUSessionType); err != nil {
					logger.CtxLog.Errorln("ActivateDcTunnelAndPDR failed", err)
					return err
				} else {
					DLFAR.ForwardingParameters = &ForwardingParameters{
						DestinationInterface: pfcptype.DestinationInterface{InterfaceValue: pfcptype.DestinationInterfaceAccess},
						OuterHeaderCreation: &pfcptype.OuterHeaderCreation{
							OuterHeaderCreationDescription: pfcptype.OuterHeaderCreationGtpUUdpIpv4,
							Ipv4Address:                    upIP,
							Teid:                           nextDLTunnel.TEID,
						},
					}
					DLFAR.forwardToChosenFTEID(nextDLDest.UPF, SplitDownlinkChooseID)
				}
			} else {
				ANUPF := dataPath.FirstDPNode
				DLPDR = ANUPF.DownLinkTunnel.PDR
				DLFAR = DLPDR.FAR
				DLFAR.ForwardingParameters = new(ForwardingParameters)
				DLFAR.ForwardingParameters.DestinationInterface.InterfaceValue = pfcptype.DestinationInterfaceAccess

				if anIP := smContext.DCTunnel.ANInformation.IPAddress; anIP != nil {
					DLFAR.ForwardingParameters.NetworkInstance = &pfcptype.NetworkInstance{
						NetworkInstance: smContext.Dnn,
						FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
					}
					DLFAR.ForwardingParameters.OuterHeaderCreation = new(pfcptype.OuterHeaderCreation)

					dlOuterHeaderCreation := DLFAR.ForwardingParameters.OuterHeaderCreation
					dlOuterHeaderCreation.OuterHeaderCreationDescription = pfcptype.OuterHeaderCreationGtpUUdpIpv4
					dlOuterHeaderCreation.Teid = smContext.DCTunnel.ANInformation.TEID
					dlOuterHeaderCreation.Ipv4Address = smContext.DCTunnel.ANInformation.IPAddress.To4()
				}
			}
		}
	}

	if err := dataPath.applyQoSBindings(smContext, precedence, bindings); err != nil {
		return err
	}
	dataPath.Activated = true
	return nil
}

func (dataPath *DataPath) DeactivateTunnelAndPDR(smContext *SMContext) {
	firstDPNode := dataPath.FirstDPNode

	var targetNodes []*DataPathNode
	for node := firstDPNode; node != nil; node = node.Next() {
		targetNodes = append(targetNodes, node)
	}
	// Deactivate Tunnels
	for _, node := range targetNodes {
		node.DeactivateUpLinkTunnel(smContext)
		node.DeactivateDownLinkTunnel(smContext)
	}

	dataPath.Activated = false
}

func (dataPath *DataPath) DeactivateDcTunnelAndPDR(smContext *SMContext) {
	firstDPNode := dataPath.FirstDPNode

	var targetNodes []*DataPathNode
	for node := firstDPNode; node != nil; node = node.Next() {
		targetNodes = append(targetNodes, node)
	}
	// Deactivate Tunnels
	for _, node := range targetNodes {
		node.DeactivateUpLinkDcTunnel(smContext)
		node.DeactivateDownLinkDcTunnel(smContext)
	}

	dataPath.Activated = false
}

func (p *DataPath) RemovePDR() {
	for curDPNode := p.FirstDPNode; curDPNode != nil; curDPNode = curDPNode.Next() {
		for _, tunnel := range []*GTPTunnel{curDPNode.UpLinkTunnel, curDPNode.DownLinkTunnel} {
			if tunnel != nil {
				for _, pdr := range tunnel.AdditionalPDRs {
					pdr.State = RULE_REMOVE
				}
			}
		}
		if curDPNode.DownLinkTunnel != nil && curDPNode.DownLinkTunnel.PDR != nil {
			curDPNode.DownLinkTunnel.PDR.State = RULE_REMOVE
			curDPNode.DownLinkTunnel.PDR.FAR.State = RULE_REMOVE
		}
		if curDPNode.UpLinkTunnel != nil && curDPNode.UpLinkTunnel.PDR != nil {
			curDPNode.UpLinkTunnel.PDR.State = RULE_REMOVE
			curDPNode.UpLinkTunnel.PDR.FAR.State = RULE_REMOVE
		}
	}
}

func (p *DataPath) GetChargingUrr(smContext *SMContext) []*URR {
	var chargingUrrs []*URR
	var urrs []*URR

	for node := p.FirstDPNode; node != nil; node = node.Next() {
		// Charging rules only apply to anchor UPF
		// Note: ULPDR and DLPDR share the same URR but have different FAR
		// See AddChargingRules() for more details
		if node.IsAnchorUPF() {
			if node.UpLinkTunnel != nil && node.UpLinkTunnel.PDR != nil {
				urrs = node.UpLinkTunnel.PDR.URR
			} else if node.DownLinkTunnel != nil && node.DownLinkTunnel.PDR != nil {
				urrs = node.DownLinkTunnel.PDR.URR
			}

			for _, urr := range urrs {
				if smContext.ChargingInfo[urr.URRID] != nil {
					chargingUrrs = append(chargingUrrs, urr)
				}
			}
		}
	}

	return chargingUrrs
}

func (p *DataPath) AddChargingRules(smContext *SMContext, chgLevel ChargingLevel,
	chgData *models.Pcf_SMPolCtrl_ChargingData, pduChgDatas []*models.Pcf_SMPolCtrl_ChargingData,
) {
	logger.ChargingLog.Tracef("AddChargingRules: type[%v], data:[%+v]", chgLevel, chgData)
	if chgData == nil && len(pduChgDatas) == 0 {
		return
	}

	for node := p.FirstDPNode; node != nil; node = node.Next() {
		// Charging rules only apply to anchor UPF
		if !node.IsAnchorUPF() {
			continue
		}

		currentUPF := node.UPF
		currentUUID := node.UPF.UUID()

		var urrsToAttach []*URR

		// A PCC rule without charging data of its own only uses the PDU session level charging.
		if chgData != nil {
			urr, chgInfo := p.CreateUrrAndChgInfo(smContext, chgData, chgLevel, currentUPF)
			if urr != nil && chgInfo != nil {
				smContext.ChargingInfo[urr.URRID] = chgInfo
				urrsToAttach = append(urrsToAttach, urr)
				logger.ChargingLog.Infof("[AddChargingRules] ChargingInfo bind URR[%d] -> RG=%d UPF=%s level=%v method=%v",
					urr.URRID, chgInfo.RatingGroup, chgInfo.UpfId, chgInfo.ChargingLevel, chgInfo.ChargingMethod)
			} else {
				logger.ChargingLog.Warnf("[AddChargingRules]URR not created for UPF=%s RG=%d", currentUUID, chgData.RatingGroup)
			}
		}

		if chgLevel != PduSessionCharging && len(pduChgDatas) > 0 {
			for _, pduData := range pduChgDatas {
				if pduUrr := p.GetOrCreateUrr(smContext, currentUPF, pduData, PduSessionCharging); pduUrr != nil {
					urrsToAttach = append(urrsToAttach, pduUrr)
				}
			}
		}

		if node.UpLinkTunnel != nil && node.UpLinkTunnel.PDR != nil {
			smContext.PDRAppendURRs(currentUUID, node.UpLinkTunnel.PDR, urrsToAttach)
		}
		if node.DownLinkTunnel != nil && node.DownLinkTunnel.PDR != nil {
			smContext.PDRAppendURRs(currentUUID, node.DownLinkTunnel.PDR, urrsToAttach)
		}
	}
}

func (p *DataPath) CreateUrrAndChgInfo(smContext *SMContext, chgData *models.Pcf_SMPolCtrl_ChargingData,
	chgLevel ChargingLevel, upf *UPF,
) (*URR, *ChargingInfo) {
	urrIdInt, err := smContext.UrrIDGenerator.Allocate()
	if err != nil {
		logger.PduSessLog.Errorln("Generate URR Id failed")
		return nil, nil
	}
	urrId := uint32(urrIdInt)

	chgInfo := &ChargingInfo{
		RatingGroup:   chgData.RatingGroup,
		ChargingLevel: chgLevel,
		UpfId:         upf.UUID(),
	}

	var newURR *URR
	var err2 error

	if chgData.Online {
		// For online charging, URR need to report based on the volume threshold and time threshold
		newURR, err2 = upf.AddURR(urrId, NewMeasureInformation(false, false), SetStartOfSDFTrigger())
		chgInfo.ChargingMethod = models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING
	} else if chgData.Offline {
		// For offline charging, URR only need to report based on the volume threshold
		newURR, err2 = upf.AddURR(urrId, NewMeasureInformation(false, false),
			NewVolumeThreshold(smContext.UrrReportThreshold))
		chgInfo.ChargingMethod = models.Chf_ConvCharging_QuotaManagementIndicator_OFFLINE_CHARGING
	} else {
		return nil, nil
	}

	if err2 != nil || newURR == nil {
		logger.PduSessLog.Errorln("new URR failed")
		return nil, nil
	}

	urr := smContext.RegisterUrr(upf.UUID(), newURR)
	return urr, chgInfo
}

func (p *DataPath) GetOrCreateUrr(smContext *SMContext, upf *UPF,
	chgData *models.Pcf_SMPolCtrl_ChargingData, chgLevel ChargingLevel,
) *URR {
	currentUUID := upf.UUID()

	for urrID, info := range smContext.ChargingInfo {
		if info.UpfId == upf.UUID() && info.ChargingLevel == PduSessionCharging && info.RatingGroup == chgData.RatingGroup {
			entry := smContext.UrrTable[currentUUID][urrID]
			if entry != nil && entry.Rule != nil && entry.RefCount > 0 && entry.State != RULE_REMOVE {
				return entry.Rule
			}
		}
	}

	urr, chgInfo := p.CreateUrrAndChgInfo(smContext, chgData, chgLevel, upf)
	if urr != nil && chgInfo != nil {
		smContext.ChargingInfo[urr.URRID] = chgInfo
		logger.ChargingLog.Infof("[GetOrCreateUrr] Created new URR[%d] for UPF=%s RG=%d Level=%v",
			urr.URRID, currentUUID, chgInfo.RatingGroup, chgLevel)
		return urr
	}

	logger.ChargingLog.Warnf("[GetOrCreateUrr] BUG: URR not created for UPF=%s RG=%d", currentUUID, chgData.RatingGroup)
	return nil
}

func validateQosFlowBinding(c *SMContext, qfi uint8, qos *models.Pcf_SMPolCtrl_QosData) error {
	session := c.SelectedSessionRule()
	if session == nil || session.AuthSessAmbr == nil {
		return fmt.Errorf("missing authorized session rule for QoS flow binding")
	}
	if qfi == 0 || qfi > 63 {
		return fmt.Errorf("invalid bound QFI %d", qfi)
	}
	if qfi != session.DefQosQFI && (qos == nil || qos.DefQosFlowIndication) {
		return fmt.Errorf("QFI %d requires dedicated QoS data", qfi)
	}
	return nil
}

// flowQER reuses an identical profile, but gives a changed profile a new ID.
// Retiring PDRs keep the old QER until PFCP removes its last reference. A new
// Create QER also makes removal of optional MBR/GBR fields unambiguous.
func flowQER(smContext *SMContext, upf *UPF, profile *QER) (*QER, error) {
	qfi := profile.QFI.QFI
	id := getQosIdKey(upf.GetUUID(), qfi)
	if qerID, ok := smContext.QerUpfMap[id]; ok {
		existing := upf.GetQERById(qerID)
		if existing == nil {
			return nil, fmt.Errorf("missing flow QER for UPF %s QFI %d", upf.UUID(), qfi)
		}
		if sameQERProfile(existing, profile) {
			return existing, nil
		}
	}
	qer, err := upf.AddQER()
	if err != nil {
		return nil, err
	}
	qer.QFI, qer.GateStatus = cloneOptionalValue(profile.QFI), cloneOptionalValue(profile.GateStatus)
	qer.MBR, qer.GBR = cloneOptionalValue(profile.MBR), cloneOptionalValue(profile.GBR)
	smContext.QerUpfMap[id] = qer.QERID
	return qer, nil
}

// Parse the complete desired profile before allocating or changing any QER.
func flowQERProfile(c *SMContext, qfi uint8, qos *models.Pcf_SMPolCtrl_QosData) (*QER, error) {
	if err := validateQosFlowBinding(c, qfi, qos); err != nil {
		return nil, err
	}
	profile := &QER{
		QFI:        &pfcptype.QFI{QFI: qfi},
		GateStatus: &pfcptype.GateStatus{ULGate: pfcptype.GateOpen, DLGate: pfcptype.GateOpen},
	}
	if qfi == c.SelectedSessionRule().DefQosQFI {
		// Default-flow indication refers to the existing profile. Session-AMBR
		// is enforced separately, not as per-flow MBR.
		return profile, nil
	}
	gbrFlow := isGBRFlow(qos)
	if gbrFlow || qos.MaxbrUl != "" || qos.MaxbrDl != "" {
		ul, err := util.BitRateTokbps(qos.MaxbrUl)
		if err != nil {
			return nil, fmt.Errorf("flow QFI %d MBR uplink: %w", qfi, err)
		}
		dl, err := util.BitRateTokbps(qos.MaxbrDl)
		if err != nil {
			return nil, fmt.Errorf("flow QFI %d MBR downlink: %w", qfi, err)
		}
		profile.MBR = &pfcptype.MBR{ULMBR: ul, DLMBR: dl}
	}
	if gbrFlow {
		ul, err := util.BitRateTokbps(qos.GbrUl)
		if err != nil {
			return nil, fmt.Errorf("flow QFI %d GBR uplink: %w", qfi, err)
		}
		dl, err := util.BitRateTokbps(qos.GbrDl)
		if err != nil {
			return nil, fmt.Errorf("flow QFI %d GBR downlink: %w", qfi, err)
		}
		profile.GBR = &pfcptype.GBR{ULGBR: ul, DLGBR: dl}
	}
	return profile, nil
}

func (p *DataPath) UpdateFlowDescription(ulFlowDesc, dlFlowDesc string) {
	for curDPNode := p.FirstDPNode; curDPNode != nil; curDPNode = curDPNode.Next() {
		curDPNode.DownLinkTunnel.PDR.PDI.SDFFilter = &pfcptype.SDFFilter{
			Bid:                     false,
			Fl:                      false,
			Spi:                     false,
			Ttc:                     false,
			Fd:                      true,
			LengthOfFlowDescription: uint16(len(dlFlowDesc)),
			FlowDescription:         []byte(dlFlowDesc),
		}
		curDPNode.UpLinkTunnel.PDR.PDI.SDFFilter = &pfcptype.SDFFilter{
			Bid:                     false,
			Fl:                      false,
			Spi:                     false,
			Ttc:                     false,
			Fd:                      true,
			LengthOfFlowDescription: uint16(len(ulFlowDesc)),
			FlowDescription:         []byte(ulFlowDesc),
		}
	}
}

func (p *DataPath) AddForwardingParameters(fwdPolicyID string, teid uint32) {
	for curDPNode := p.FirstDPNode; curDPNode != nil; curDPNode = curDPNode.Next() {
		if curDPNode.IsAnchorUPF() {
			curDPNode.UpLinkTunnel.PDR.FAR.ForwardingParameters.ForwardingPolicyID = fwdPolicyID
			// TODO: Support the RouteInfo in targetTraRouting
			// TODO: Check the message is only presents one of RouteInfo or RouteProfId and sends failure message to the PCF
			// } else if routeInfo := targetTraRouting.RouteInfo; routeInfo != nil {
			// 	locToRouteIP := net.ParseIP(routeInfo.Ipv4Addr)
			// 	curDPNode.UpLinkTunnel.PDR.FAR.ForwardingParameters.OuterHeaderCreation = &pfcptype.OuterHeaderCreation{
			// 		OuterHeaderCreationDescription: pfcptype.OuterHeaderCreationUdpIpv4,
			// 		Ipv4Address:                    locToRouteIP,
			// 		PortNumber:                     uint16(routeInfo.PortNumber),
			// 	}
			// }
		}
		// get old TEID
		// TODO: remove this if RAN tunnel issue is fixed, because the AN tunnel is only one
		if curDPNode.IsANUPF() {
			curDPNode.UpLinkTunnel.PDR.PDI.LocalFTeid.Teid = teid
		}
	}
}

func (dataPath *DataPath) CopyFirstDPNode() *DataPathNode {
	if dataPath.FirstDPNode == nil {
		return nil
	}
	var firstNode *DataPathNode = nil
	var parentNode *DataPathNode = nil
	for node := dataPath.FirstDPNode; node != nil; node = node.Next() {
		newNode := NewDataPathNode()
		if firstNode == nil {
			firstNode = newNode
		}
		newNode.UPF = node.UPF
		if parentNode != nil {
			newNode.AddPrev(parentNode)
			parentNode.AddNext(newNode)
		}
		parentNode = newNode
	}
	return firstNode
}

func getQosIdKey(uuid uuid.UUID, qfi uint8) string {
	return uuid.String() + ":" + strconv.Itoa(int(qfi))
}

func isGBRFlow(qos *models.Pcf_SMPolCtrl_QosData) bool {
	if qos == nil {
		return false
	}
	_, ok := standardGbr5QIs[qos.Var5qi]
	return ok
}
