package processor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"

	"github.com/wmnsk/go-pfcp/ie"
	goPfcpMessage "github.com/wmnsk/go-pfcp/message"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/amf/Comm"
	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	business_metrics "github.com/free5gc/smf/internal/metrics/business"
	pfcp_message "github.com/free5gc/smf/internal/pfcp/message"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

type PFCPState struct {
	upf     *smf_context.UPF
	pdrList []*smf_context.PDR
	farList []*smf_context.FAR
	barList []*smf_context.BAR
	qerList []*smf_context.QER
	urrList []*smf_context.URR
}

func (state *PFCPState) addPDRs(pdrs ...*smf_context.PDR) {
	state.pdrList = append(state.pdrList, pdrs...)
	for _, pdr := range pdrs {
		state.farList = append(state.farList, pdr.FAR)
	}
}

// Session clients return ordinary errors for known failures before sending.
// Errors after a request may have reached the UPF wrap ErrPFCPOutcomeUnknown
// from the context package, so callers do not retry them as unsent operations.
type SessionEstablishmentPFCPClient interface {
	SendSessionEstablishmentRequest(
		context.Context, *goPfcpMessage.SessionEstablishmentRequest, *net.UDPAddr, uint64,
	) (*goPfcpMessage.SessionEstablishmentResponse, error)
}

type SessionModificationPFCPClient interface {
	SendSessionModificationRequest(
		context.Context, *goPfcpMessage.SessionModificationRequest, *net.UDPAddr, uint64,
	) (*goPfcpMessage.SessionModificationResponse, error)
}

type SessionDeletionPFCPClient interface {
	SendSessionDeletionRequest(
		context.Context, *goPfcpMessage.SessionDeletionRequest, *net.UDPAddr, uint64,
	) (*goPfcpMessage.SessionDeletionResponse, error)
}

type SendPfcpResult struct {
	Status smf_context.PFCPSessionResponseStatus
	Err    error
	// Uncertain means the request may have changed the remote session.
	Uncertain bool
}

type pfcpActivationResult struct {
	success bool
	changed bool
}

// ActivateUPFSession send all datapaths to UPFs and send result to UE
// It returns after all PFCP response have been returned or timed out,
// and before sending N1N2MessageTransfer request if it is needed.
// The return value reports whether all required PFCP operations succeeded.
func (p *Processor) ActivateUPFSession(
	smContext *smf_context.SMContext,
	notifyUeHander func(*smf_context.SMContext, bool),
) bool {
	return p.activateUPFSession(smContext, notifyUeHander).success
}

func (p *Processor) activateUPFSession(
	smContext *smf_context.SMContext,
	notifyUeHander func(*smf_context.SMContext, bool),
) pfcpActivationResult {
	smContext.Log.Traceln("In ActivateUPFSession")
	if _, recovering := p.pfcpRecoveries.Load(smContext); recovering {
		if notifyUeHander != nil {
			notifyUeHander(smContext, false)
		}
		return pfcpActivationResult{}
	}

	pfcpPool := make(map[string]*PFCPState)

	for _, dataPath := range smContext.Tunnel.DataPathPool {
		if !dataPath.Activated {
			continue
		}
		for node := dataPath.FirstDPNode; node != nil; node = node.Next() {
			state := pfcpStateForTunnels(node.UPF, node.UpLinkTunnel, node.DownLinkTunnel)
			pdrList, farList, qerList, urrList := state.pdrList, state.farList, state.qerList, state.urrList

			pfcpState := pfcpPool[node.GetNodeIP()]
			if pfcpState == nil {
				pfcpPool[node.GetNodeIP()] = &PFCPState{
					upf:     node.UPF,
					pdrList: pdrList,
					farList: farList,
					qerList: qerList,
					urrList: urrList,
				}
			} else {
				pfcpState.pdrList = append(pfcpState.pdrList, pdrList...)
				pfcpState.farList = append(pfcpState.farList, farList...)
				pfcpState.qerList = append(pfcpState.qerList, qerList...)
				pfcpState.urrList = append(pfcpState.urrList, urrList...)
			}
		}
	}

	establishmentTargets := make(map[string]*PFCPState)
	targets := make(map[string]*PFCPState)

	for ip, pfcp := range pfcpPool {
		sessionContext := smContext.PFCPContext[ip]
		if sessionContext != nil && sessionContext.RemoteSEID != 0 && !pfcp.hasPendingChanges(smContext) {
			continue
		}
		targets[ip] = pfcp
		urrIds := []uint32{}
		for _, urr := range pfcp.urrList {
			urrIds = append(urrIds, urr.URRID)
		}
		logger.PduSessLog.Tracef("[ActivateUPFSession] About to send to UPF[%s]: %d PDRs, %d FARs, "+
			"%d URRs (aggregated IDs: %v)", ip, len(pfcp.pdrList), len(pfcp.farList), len(pfcp.urrList), urrIds)
		if sessionContext == nil || sessionContext.RemoteSEID == 0 {
			establishmentTargets[ip] = pfcp
		}
	}

	result := p.sendInRounds(smContext, targets, func(ip string, pfcp *PFCPState, resChan chan SendPfcpResult) {
		if establishmentTargets[ip] != nil {
			go p.establishPfcpSession(smContext, pfcp, resChan)
		} else {
			go p.modifyExistingPfcpSession(smContext, pfcp, resChan, "")
		}
	})

	// Initial PDU Session Establishment is atomic across every required UPF.
	// Roll back only sessions created by this activation; never delete a
	// pre-existing PFCP session that was merely being modified.
	if !result.success && notifyUeHander != nil {
		if err := p.rollbackEstablishedPfcpSessions(smContext, establishmentTargets); err != nil {
			logger.PduSessLog.Errorf("rollback partially established PFCP sessions: %v", err)
		}
	}
	if notifyUeHander != nil {
		notifyUeHander(smContext, result.success)
	}
	return result
}

// sendInRounds sends the request of each UPF of states with send, in rounds of
// parallel requests. A UPF whose uplink forwards to the tunnel of another UPF
// of states that allocates the F-TEIDs waits for that UPF's answer, which has
// the F-TEID (TS 29.244 5.5.3): the anchor goes first, then each UPF toward
// the AN. The FARs sent buffering until their peer chose its F-TEID, the
// downlink of each UPF toward the one before it, are updated last.
func (p *Processor) sendInRounds(
	smContext *smf_context.SMContext,
	states map[string]*PFCPState,
	send func(ip string, state *PFCPState, resChan chan SendPfcpResult),
) pfcpActivationResult {
	result := pfcpActivationResult{success: true}
	pending := maps.Clone(states)
	for round := readyPfcpTargets(smContext, pending); len(round) != 0; round = readyPfcpTargets(smContext, pending) {
		resChan := make(chan SendPfcpResult)
		for ip, state := range round {
			delete(pending, ip)
			send(ip, state, resChan)
		}
		roundResult := collectPfcpResults(len(round), resChan)
		result.changed = result.changed || roundResult.changed
		close(resChan)
		if !roundResult.success {
			result.success = false
			return result
		}
	}
	if len(pending) != 0 {
		result.success = false
		return result
	}
	peerResult := p.sendPeerPendingFARs(smContext, states)
	result.success = peerResult.success
	result.changed = result.changed || peerResult.changed
	return result
}

// readyPfcpTargets are the UPFs of pending whose uplink forwards to no tunnel
// of another UPF of pending that has yet to choose its F-TEID.
func readyPfcpTargets(
	smContext *smf_context.SMContext, pending map[string]*PFCPState,
) map[string]*PFCPState {
	ready := make(map[string]*PFCPState, len(pending))
	for ip, state := range pending {
		waits := false
		for _, far := range state.farList {
			if far.PeerUPF != nil && far.ForwardingParameters != nil &&
				far.ForwardingParameters.DestinationInterface.InterfaceValue == pfcptype.DestinationInterfaceCore &&
				smContext.ChosenFTEID(far.PeerUPF, far.PeerChooseID) == nil &&
				pending[far.PeerUPF.NodeID.ResolveNodeIdToIp().String()] != nil {
				waits = true
				break
			}
		}
		if !waits {
			ready[ip] = state
		}
	}
	return ready
}

// sendPeerPendingFARs updates each FAR that was sent buffering, now that the
// UPF that it forwards to chose its F-TEID.
func (p *Processor) sendPeerPendingFARs(
	smContext *smf_context.SMContext, states map[string]*PFCPState,
) pfcpActivationResult {
	resChan := make(chan SendPfcpResult)
	sent := 0
	for _, state := range states {
		var farList []*smf_context.FAR
		for _, far := range state.farList {
			if far.PeerPending && smContext.ChosenFTEID(far.PeerUPF, far.PeerChooseID) != nil {
				far.State = smf_context.RULE_UPDATE
				farList = append(farList, far)
			}
		}
		if len(farList) != 0 {
			sent++
			go p.modifyExistingPfcpSession(smContext, &PFCPState{upf: state.upf, farList: farList}, resChan, "")
		}
	}
	result := collectPfcpResults(sent, resChan)
	close(resChan)
	return result
}

func (p *Processor) QueryReport(smContext *smf_context.SMContext, upf *smf_context.UPF,
	urrs []*smf_context.URR, reportResaon models.Chf_ConvCharging_TriggerType,
) {
	for _, urr := range urrs {
		smContext.SetUrrState(upf.UUID(), urr.URRID, smf_context.RULE_QUERY)
	}

	pfcpState := &PFCPState{
		upf:     upf,
		urrList: urrs,
	}

	resChan := make(chan SendPfcpResult)
	go p.modifyExistingPfcpSession(smContext, pfcpState, resChan, reportResaon)
	pfcpResult := <-resChan

	if pfcpResult.Err != nil {
		logger.PduSessLog.Errorf("Query URR Report by PFCP Session Mod Request fail: %v", pfcpResult.Err)
		return
	}
}

func (p *Processor) establishPfcpSession(
	smContext *smf_context.SMContext,
	state *PFCPState,
	resCh chan<- SendPfcpResult,
) {
	logger.PduSessLog.Infoln("Sending PFCP Session Establishment Request")

	fail := func(err error) {
		logger.PduSessLog.Warnf("PFCP Session Establishment failed: %+v", err)
		resCh <- SendPfcpResult{
			Status:    smf_context.SessionEstablishFailed,
			Err:       err,
			Uncertain: true,
		}
	}
	if state == nil || state.upf == nil {
		fail(fmt.Errorf("PFCP Session Establishment has no target UPF"))
		return
	}
	if _, recovering := p.pfcpRecoveries.Load(smContext); recovering {
		fail(errPFCPRecoveryPending)
		return
	}
	associationContext, finishSessionWork, err := state.upf.BeginSessionWork()
	if err != nil {
		fail(err)
		return
	}
	defer finishSessionWork()

	nodeIP := state.upf.NodeID.ResolveNodeIdToIp()
	nodeIPString := nodeIP.String()
	sessionContext, exists := smContext.PFCPContext[nodeIPString]
	if !exists || sessionContext == nil {
		fail(fmt.Errorf("PFCP session context for UPF %s does not exist", nodeIPString))
		return
	}

	request, changes, err := pfcp_message.PrepareSessionEstablishmentRequest(
		state.upf.NodeID, nodeIPString, state.upf.UUID(), smContext,
		state.pdrList, state.farList, state.barList, state.qerList, state.urrList,
	)
	if err != nil {
		fail(fmt.Errorf("build PFCP Session Establishment Request: %w", err))
		return
	}

	client, ok := p.getActivePFCPClient().(SessionEstablishmentPFCPClient)
	if !ok {
		fail(fmt.Errorf("go-pfcp Session Establishment client is not configured"))
		return
	}
	response, err := client.SendSessionEstablishmentRequest(
		associationContext, request,
		&net.UDPAddr{IP: nodeIP, Port: pfcpPeerPort},
		sessionContext.LocalSEID,
	)
	if err != nil {
		if uncertainSessionError(err) {
			sessionContext.RuleStateError = err
		}
		fail(err)
		return
	}
	if response == nil {
		fail(uncertainPFCPResult(sessionContext, fmt.Errorf("PFCP Session Establishment client returned a nil response")))
		return
	}
	if response.Cause == nil {
		fail(uncertainPFCPResult(sessionContext, fmt.Errorf("PFCP Session Establishment Response is missing Cause")))
		return
	}

	cause, err := response.Cause.Cause()
	if err != nil {
		fail(uncertainPFCPResult(sessionContext, fmt.Errorf("decode PFCP Session Establishment Cause: %w", err)))
		return
	}
	if cause != ie.CauseRequestAccepted {
		if cause < 64 {
			// TS 29.244 V17.10.0, 6.3.2.2 and 5.2.9: partial acceptance
			// needs PSUCC. We advertise CPFunctionFeatures(0), not PSUCC,
			// so an unexpected acceptance cannot be treated as rejection.
			sessionContext.RuleStateError = fmt.Errorf("PFCP Session Establishment outcome requires recovery (Cause %d)", cause)
		}
		fail(fmt.Errorf("PFCP Session Establishment rejected with Cause %d", cause))
		return
	}

	if response.UPFSEID == nil {
		fail(uncertainPFCPResult(sessionContext,
			fmt.Errorf("accepted PFCP Session Establishment Response is missing UP F-SEID")))
		return
	}
	upfFSEID, err := response.UPFSEID.FSEID()
	if err != nil {
		fail(uncertainPFCPResult(sessionContext, fmt.Errorf("decode PFCP Session Establishment UP F-SEID: %w", err)))
		return
	}
	// Store the UPF SEID as soon as an accepted response identifies the remote
	// session. If a Created PDR is malformed, later cleanup still knows which
	// remote session must be deleted.
	sessionContext.RemoteSEID = upfFSEID.SEID
	if err = applyCreatedPDRs(response.CreatedPDR, request.CreatePDR, sessionContext, state.pdrList); err != nil {
		fail(uncertainPFCPResult(sessionContext, err))
		return
	}
	if err = applyCreatedTrafficEndpoints(
		response.CreatedTrafficEndpoint, request.CreateTrafficEndpoint, sessionContext,
	); err != nil {
		fail(uncertainPFCPResult(sessionContext, err))
		return
	}

	changes.Commit()
	logger.PduSessLog.Infoln("Received PFCP Session Establishment Accepted Response")
	resCh <- SendPfcpResult{Status: smf_context.SessionEstablishSuccess}
}

func applyCreatedPDRs(
	createdPDRs []*ie.IE,
	createPDRs []*ie.IE,
	sessionContext *smf_context.PFCPSessionContext,
	requestedPDRs []*smf_context.PDR,
) error {
	pdrByID := make(map[uint16]*smf_context.PDR, len(requestedPDRs)+len(sessionContext.PDRs))
	for id, pdr := range sessionContext.PDRs {
		pdrByID[id] = pdr
	}
	for _, pdr := range requestedPDRs {
		if pdr != nil {
			pdrByID[pdr.PDRID] = pdr
		}
	}

	for _, createdPDR := range createdPDRs {
		if createdPDR == nil {
			return fmt.Errorf("PFCP Session Establishment Response contains a nil created PDR")
		}
		children, err := createdPDR.CreatedPDR()
		if err != nil {
			return fmt.Errorf("decode Created PDR: %w", err)
		}
		var pdrIDIE, fteidIE *ie.IE
		for _, child := range children {
			switch child.Type {
			case ie.PDRID:
				pdrIDIE = child
			case ie.FTEID:
				fteidIE = child
			}
		}
		if pdrIDIE == nil {
			return fmt.Errorf("created PDR is missing PDR ID")
		}
		pdrID, err := pdrIDIE.PDRID()
		if err != nil {
			return fmt.Errorf("decode Created PDR ID: %w", err)
		}
		// F-TEID is present only when the UPF allocated it (for example, when
		// the Create PDR requested CH=1). A Created PDR without F-TEID needs no
		// local rule update.
		if fteidIE == nil {
			continue
		}
		fteid, err := fteidIE.FTEID()
		if err != nil {
			return fmt.Errorf("decode F-TEID for Created PDR %d: %w", pdrID, err)
		}
		pdr := pdrByID[pdrID]
		if pdr == nil {
			return fmt.Errorf("created PDR refers to unknown PDR ID %d", pdrID)
		}
		asked := pdr.PDI.LocalFTeid
		pdr.PDI.LocalFTeid = &pfcptype.FTEID{
			Chid:        fteid.HasChID(),
			Ch:          fteid.HasCh(),
			V4:          fteid.HasIPv4(),
			V6:          fteid.HasIPv6(),
			Teid:        fteid.TEID,
			Ipv4Address: append(net.IP(nil), fteid.IPv4Address...),
			Ipv6Address: append(net.IP(nil), fteid.IPv6Address...),
			ChooseId:    fteid.ChooseID,
		}
		// The F-TEID of the PDRs that ask with this CHOOSE ID, which a later
		// PDR of the same tunnel names.
		if asked != nil && asked.Ch && asked.Chid {
			chosen := *pdr.PDI.LocalFTeid
			chosen.Chid, chosen.ChooseId = false, 0
			sessionContext.SetChosenFTEID(asked.ChooseId, &chosen)
		}
	}
	// TS 29.244 5.5.3: the UP function returns the F-TEID of each PDR that
	// asked it to choose one; a tunnel without it cannot be used. A PDR that
	// refers to a Traffic Endpoint has the Traffic Endpoint's.
	for _, createPDR := range createPDRs {
		pdrID, err := createPDR.PDRID()
		if err != nil {
			return fmt.Errorf("decode Create PDR ID: %w", err)
		}
		if pdr := pdrByID[pdrID]; pdr != nil && pdr.PDI.TrafficEndpointID == 0 &&
			pdr.PDI.LocalFTeid != nil && pdr.PDI.LocalFTeid.Ch {
			return fmt.Errorf("the UPF returned no F-TEID for PDR %d, which asked it to choose one", pdrID)
		}
	}
	return nil
}

// applyCreatedTrafficEndpoints records each Traffic Endpoint that a request
// created, with the F-TEID that the UPF chose for it, from the Created
// Traffic Endpoints of the response (TS 29.244 5.2.1A.2, 7.5.3.5).
func applyCreatedTrafficEndpoints(
	created []*ie.IE, requested []*ie.IE, sessionContext *smf_context.PFCPSessionContext,
) error {
	chosen := make(map[uint8]*pfcptype.FTEID, len(created))
	for _, endpoint := range created {
		id, err := endpoint.TrafficEndpointID()
		if err != nil {
			return fmt.Errorf("decode Created Traffic Endpoint ID: %w", err)
		}
		fteid, err := endpoint.LocalFTEID()
		if err != nil {
			continue
		}
		chosen[id] = &pfcptype.FTEID{
			V4: fteid.HasIPv4(), V6: fteid.HasIPv6(), Teid: fteid.TEID,
			Ipv4Address: append(net.IP(nil), fteid.IPv4Address...),
			Ipv6Address: append(net.IP(nil), fteid.IPv6Address...),
		}
	}
	for _, endpoint := range requested {
		id, err := endpoint.TrafficEndpointID()
		if err != nil {
			return fmt.Errorf("decode Create Traffic Endpoint ID: %w", err)
		}
		if chosen[id] == nil {
			return fmt.Errorf("the UPF returned no F-TEID for Traffic Endpoint %d, which asked it to choose one", id)
		}
		sessionContext.TrafficEndpointCreated(id, chosen[id])
	}
	return nil
}

// rollbackEstablishedPfcpSessions deletes only PFCP sessions that were
// created during the failed activation and therefore now have a RemoteSEID.
// Deletions run concurrently so one slow UPF does not serialize every peer's
// transaction timeout. A RemoteSEID is cleared only after an accepted delete.
func (p *Processor) rollbackEstablishedPfcpSessions(
	smContext *smf_context.SMContext,
	establishmentTargets map[string]*PFCPState,
) error {
	type rollbackTarget struct {
		ip             string
		upf            *smf_context.UPF
		sessionContext *smf_context.PFCPSessionContext
		remoteSEID     uint64
	}
	targets := make([]rollbackTarget, 0, len(establishmentTargets))
	errList := make([]error, 0)
	for ip, state := range establishmentTargets {
		sessionContext := smContext.PFCPContext[ip]
		if sessionContext == nil || sessionContext.RemoteSEID == 0 {
			continue
		}
		if state == nil || state.upf == nil {
			errList = append(errList, fmt.Errorf("UPF %s has a remote PFCP session but no rollback target", ip))
			continue
		}
		targets = append(targets, rollbackTarget{
			ip:             ip,
			upf:            state.upf,
			sessionContext: sessionContext,
			remoteSEID:     sessionContext.RemoteSEID,
		})
	}

	type rollbackResult struct {
		target rollbackTarget
		err    error
	}
	resultCh := make(chan rollbackResult, len(targets))
	for _, target := range targets {
		go func() {
			resultCh <- rollbackResult{
				target: target,
				err: p.deleteEstablishedPfcpSession(
					target.upf, target.sessionContext.LocalSEID, target.remoteSEID,
				),
			}
		}()
	}
	for range targets {
		result := <-resultCh
		if result.err != nil {
			errList = append(errList, fmt.Errorf("UPF %s: %w", result.target.ip, result.err))
			continue
		}
		// Do not clear a newer session if another lifecycle operation replaced
		// the SEID while this deletion was in flight.
		if result.target.sessionContext.RemoteSEID == result.target.remoteSEID {
			result.target.sessionContext.ForgetRemoteSession()
		}
	}
	return errors.Join(errList...)
}

func (p *Processor) deleteEstablishedPfcpSession(
	upf *smf_context.UPF,
	localSEID uint64,
	remoteSEID uint64,
) error {
	associationContext, err := upf.AssociationContext()
	if err != nil {
		return err
	}
	_, err = p.requestSessionDeletion(associationContext, upf, localSEID, remoteSEID)
	return err
}

func (p *Processor) sendSessionModificationRequest(
	smContext *smf_context.SMContext,
	state *PFCPState,
) (*goPfcpMessage.SessionModificationResponse, error) {
	if state == nil || state.upf == nil {
		return nil, fmt.Errorf("PFCP Session Modification has no target UPF")
	}
	if _, recovering := p.pfcpRecoveries.Load(smContext); recovering {
		return nil, errPFCPRecoveryPending
	}
	associationContext, finishSessionWork, err := state.upf.BeginSessionWork()
	if err != nil {
		return nil, err
	}
	defer finishSessionWork()

	nodeIP := state.upf.NodeID.ResolveNodeIdToIp()
	nodeIPString := nodeIP.String()
	sessionContext := smContext.PFCPContext[nodeIPString]
	if sessionContext == nil {
		return nil, fmt.Errorf("PFCP session context for UPF %s does not exist", nodeIPString)
	}
	request, changes, err := pfcp_message.PrepareSessionModificationRequest(
		nodeIPString, state.upf.UUID(), smContext,
		state.pdrList, state.farList, state.barList, state.qerList, state.urrList,
	)
	if err != nil {
		return nil, fmt.Errorf("build PFCP Session Modification Request: %w", err)
	}
	client, ok := p.getActivePFCPClient().(SessionModificationPFCPClient)
	if !ok {
		return nil, fmt.Errorf("go-pfcp Session Modification client is not configured")
	}
	response, err := client.SendSessionModificationRequest(
		associationContext, request,
		&net.UDPAddr{IP: nodeIP, Port: pfcpPeerPort},
		sessionContext.LocalSEID,
	)
	if err != nil {
		if uncertainSessionError(err) {
			return nil, p.queuePFCPModificationRecovery(smContext, sessionContext, err)
		}
		return nil, err
	}
	if response == nil || response.Cause == nil {
		return nil, p.queuePFCPModificationRecovery(smContext, sessionContext,
			fmt.Errorf("PFCP Session Modification Response is missing Cause"))
	}
	cause, err := response.Cause.Cause()
	if err != nil {
		return nil, p.queuePFCPModificationRecovery(smContext, sessionContext,
			fmt.Errorf("decode PFCP Session Modification Cause: %w", err))
	}
	if cause == ie.CauseRequestAccepted {
		if err = applyCreatedPDRs(response.CreatedPDR, request.CreatePDR, sessionContext, state.pdrList); err != nil {
			return nil, p.queuePFCPModificationRecovery(smContext, sessionContext, err)
		}
		if err = applyCreatedTrafficEndpoints(
			response.CreatedUpdatedTrafficEndpoint, request.CreateTrafficEndpoint, sessionContext,
		); err != nil {
			return nil, p.queuePFCPModificationRecovery(smContext, sessionContext, err)
		}
		changes.Commit()
	} else if cause < 64 {
		// TS 29.244 V17.10.0, 6.3.3.2 and 5.2.9: PSUCC is not
		// negotiated; unexpected acceptance requires session recovery.
		return nil, p.queuePFCPModificationRecovery(smContext, sessionContext,
			fmt.Errorf("PFCP Session Modification outcome requires recovery (Cause %d)", cause))
	}
	return response, nil
}

// TS 29.244 V17.10.0, 6.4: timeouts and malformed responses do not prove
// rejection. Our policy blocks fresh rule requests until session recovery.
func uncertainSessionError(err error) bool {
	if errors.Is(err, smf_context.ErrPFCPRequestNotSent) {
		return false
	}
	return errors.Is(err, smf_context.ErrPFCPOutcomeUnknown) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled)
}

func uncertainPFCPResult(session *smf_context.PFCPSessionContext, err error) error {
	session.RuleStateError = fmt.Errorf("PFCP rule state requires session recovery: %w", err)
	return session.RuleStateError
}

func (p *Processor) modifyExistingPfcpSession(
	smContext *smf_context.SMContext,
	state *PFCPState,
	resCh chan<- SendPfcpResult,
	reportReason models.Chf_ConvCharging_TriggerType,
) {
	logger.PduSessLog.Infoln("Sending PFCP Session Modification Request")
	response, err := p.sendSessionModificationRequest(smContext, state)
	if err != nil {
		logger.PduSessLog.Warnf("Sending PFCP Session Modification Request error: %+v", err)
		resCh <- SendPfcpResult{Status: smf_context.SessionUpdateFailed, Err: err, Uncertain: true}
		return
	}
	if response.Cause == nil {
		resCh <- SendPfcpResult{
			Status:    smf_context.SessionUpdateFailed,
			Err:       fmt.Errorf("PFCP Session Modification Response is missing Cause"),
			Uncertain: true,
		}
		return
	}
	cause, err := response.Cause.Cause()
	if err != nil {
		resCh <- SendPfcpResult{
			Status:    smf_context.SessionUpdateFailed,
			Err:       fmt.Errorf("decode PFCP Session Modification Cause: %w", err),
			Uncertain: true,
		}
		return
	}
	if cause != ie.CauseRequestAccepted {
		resCh <- SendPfcpResult{
			Status: smf_context.SessionUpdateFailed,
			Err:    fmt.Errorf("PFCP Session Modification rejected with Cause %d", cause),
			// TS 29.244 V17.10.0, 6.3.3.3: a rejection preserves the old
			// rules. Partial acceptance or a missing session cannot establish that.
			Uncertain: cause < ie.CauseRequestRejected || cause == ie.CauseSessionContextNotFound,
		}
		return
	}

	logger.PduSessLog.Infoln("Received PFCP Session Modification Accepted Response")
	if len(response.UsageReport) != 0 {
		if err = smContext.HandleReports(response.UsageReport, state.upf.NodeID, reportReason); err != nil {
			logger.PduSessLog.Errorf(
				"decode one or more PFCP Session Modification Usage Reports; valid reports were preserved: %v",
				err,
			)
		}
	}
	resCh <- SendPfcpResult{Status: smf_context.SessionUpdateSuccess}
}

func waitAllPfcpRsp(
	smContext *smf_context.SMContext,
	pfcpPoolLen int,
	resChan <-chan SendPfcpResult,
	notifyUeHander func(*smf_context.SMContext, bool),
) bool {
	result := collectPfcpResults(pfcpPoolLen, resChan)
	if notifyUeHander != nil {
		notifyUeHander(smContext, result.success)
	}
	return result.success
}

func collectPfcpResults(count int, results <-chan SendPfcpResult) pfcpActivationResult {
	result := pfcpActivationResult{success: true}
	for range count {
		res := <-results
		failed := res.Status == smf_context.SessionEstablishFailed || res.Status == smf_context.SessionUpdateFailed
		result.success = result.success && !failed
		result.changed = result.changed || !failed || res.Uncertain
	}
	return result
}

func (p *Processor) EstHandler(isDone <-chan struct{},
	smContext *smf_context.SMContext, success bool,
) {
	// Waiting for Create SMContext Request completed
	if isDone != nil {
		<-isDone
	}
	if success {
		p.sendPDUSessionEstablishmentAccept(smContext)
	} else {
		business_metrics.IncrPduSessionEstablishmentFailure(business_metrics.ESTABLISHMENT_PFCP_FAILURE)
		// TODO: set appropriate 5GSM cause according to PFCP cause value
		p.sendPDUSessionEstablishmentReject(smContext, nasie.Cause5GSM_NwFailure)
	}
}

func ModHandler(smContext *smf_context.SMContext, success bool) {
}

func (p *Processor) sendPDUSessionEstablishmentReject(
	smContext *smf_context.SMContext,
	nasErrorCause uint8,
) {
	// Local/NF cleanup must not depend on whether AMF notification succeeds.
	// The actual SMContext removal waits for the caller-held SMLock, so this
	// defer is safe while the establishment goroutine is still finishing.
	defer p.RemoveSMContextFromAllNF(smContext, true)

	smNasBuf, err := smf_context.BuildGSMPDUSessionEstablishmentReject(
		smContext, nasErrorCause)
	if err != nil {
		logger.PduSessLog.Errorf("Build GSM PDUSessionEstablishmentReject failed: %s", err)
		return
	}

	n1n2Request := models.N1N2MessageTransferRequestBody{
		BinaryDataN1Message: &multipart.RelatedContent{ContentID: "GSM_NAS", Content: smNasBuf},
		JsonData: &models.Amf_Comm_N1N2MessageTransferReqData{
			PduSessionId: smContext.PDUSessionID,
			N1MessageContainer: &models.Amf_Comm_N1MessageContainer{
				N1MessageClass:   "SM",
				N1MessageContent: &models.RefToBinaryData{ContentId: "GSM_NAS"},
			},
		},
	}

	smContext.SetState(smf_context.InActive)

	ctx, _, errToken := smf_context.GetSelf().GetTokenCtxForNFInstance(
		models.Nrf_NFMgmt_ServiceName_NAMF_COMM, models.Nrf_NFMgmt_NFType_AMF, smContext.AMFProfile.NfInstanceId)
	if errToken != nil {
		logger.PduSessLog.Warnf("Get NAMF_COMM context failed: %s", errToken)
		return
	}
	rspData, err := p.Consumer().
		N1N2MessageTransfer(ctx, smContext.Supi, n1n2Request, smContext.CommunicationClientApiPrefix)
	if err != nil || rspData == nil {
		logger.ConsumerLog.Warnf("N1N2MessageTransfer for SendPDUSessionEstablishmentReject failed: %+v", err)
		return
	}

	if rspData.Cause == models.Amf_Comm_N1N2MessageTransferCause_N1_MSG_NOT_TRANSFERRED {
		logger.PduSessLog.Warnf("%v", rspData.Cause)
	}
}

func (p *Processor) sendPDUSessionEstablishmentAccept(
	smContext *smf_context.SMContext,
) {
	smNasBuf, err := smf_context.BuildGSMPDUSessionEstablishmentAccept(smContext)
	if err != nil {
		logger.PduSessLog.Errorf("Build GSM PDUSessionEstablishmentAccept failed: %s", err)
		business_metrics.IncrPduSessionEstablishmentFailure(business_metrics.ESTABLISHMENT_ACCEPT_BUILD_FAILURE)
		p.releaseFailedEstablishment(smContext, true)
		return
	}

	n2Pdu, err := smf_context.BuildPDUSessionResourceSetupRequestTransfer(smContext)
	if err != nil {
		logger.PduSessLog.Errorf("Build PDUSessionResourceSetupRequestTransfer failed: %s", err)
		business_metrics.IncrPduSessionEstablishmentFailure(business_metrics.ESTABLISHMENT_ACCEPT_BUILD_FAILURE)
		p.releaseFailedEstablishment(smContext, true)
		return
	}

	n1n2Request := models.N1N2MessageTransferRequestBody{
		BinaryDataN1Message:     &multipart.RelatedContent{ContentID: "GSM_NAS", Content: smNasBuf},
		BinaryDataN2Information: &multipart.RelatedContent{ContentID: "N2SmInformation", Content: n2Pdu},
		JsonData: &models.Amf_Comm_N1N2MessageTransferReqData{
			PduSessionId: smContext.PDUSessionID,
			N1MessageContainer: &models.Amf_Comm_N1MessageContainer{
				N1MessageClass:   "SM",
				N1MessageContent: &models.RefToBinaryData{ContentId: "GSM_NAS"},
			},
			N2InfoContainer: &models.Amf_Comm_N2InfoContainer{
				N2InformationClass: models.Amf_Comm_N2InformationClass_SM,
				SmInfo: &models.Amf_Comm_N2SmInformation{
					PduSessionId: smContext.PDUSessionID,
					N2InfoContent: &models.Amf_Comm_N2InfoContent{
						NgapIeType: models.Amf_Comm_NgapIeType_PDU_RES_SETUP_REQ,
						NgapData: &models.RefToBinaryData{
							ContentId: "N2SmInformation",
						},
					},
					SNssai: smContext.SNssai,
				},
			},
		},
	}

	ctx, _, err := smf_context.GetSelf().GetTokenCtxForNFInstance(
		models.Nrf_NFMgmt_ServiceName_NAMF_COMM, models.Nrf_NFMgmt_NFType_AMF, smContext.AMFProfile.NfInstanceId)
	if err != nil {
		logger.PduSessLog.Warnf("Get NAMF_COMM context failed: %s", err)
		business_metrics.IncrPduSessionEstablishmentFailure(business_metrics.ESTABLISHMENT_AMF_TOKEN_FAILURE)
		p.releaseFailedEstablishment(smContext, true)
		return
	}

	rspData, err := p.Consumer().
		N1N2MessageTransfer(ctx, smContext.Supi, n1n2Request, smContext.CommunicationClientApiPrefix)
	if err != nil || rspData == nil {
		logger.ConsumerLog.Warnf("N1N2MessageTransfer for sendPDUSessionEstablishmentAccept failed: %+v", err)
		business_metrics.IncrPduSessionEstablishmentFailure(business_metrics.ESTABLISHMENT_N1N2_FAILURE)
		// TS 29.518 clause 5.2.2.3.1.2: on INVALID_SM_CONTEXT the SMF shall remove
		// the SM Context and shall not send SMContextStatusNotification. Other
		// failures do not tell whether the AMF delivered the Accept.
		if n1n2TransferProblemCause(err) == "INVALID_SM_CONTEXT" {
			p.releaseFailedEstablishment(smContext, false)
		}
		return
	}

	smContext.SetState(smf_context.Active)
	business_metrics.IncrPduSessionEstablishmentSuccess()

	if rspData.Cause == models.Amf_Comm_N1N2MessageTransferCause_N1_MSG_NOT_TRANSFERRED {
		logger.PduSessLog.Warnf("%v", rspData.Cause)
	}
}

// releaseFailedEstablishment undoes a PDU Session Establishment whose PFCP
// sessions are installed but whose Accept was not delivered to the UE.
func (p *Processor) releaseFailedEstablishment(smContext *smf_context.SMContext, sendNotification bool) {
	// Local/NF cleanup must not depend on whether PFCP Session Deletion
	// succeeds. The actual SMContext removal waits for the caller-held SMLock.
	defer p.RemoveSMContextFromAllNF(smContext, sendNotification)

	for _, res := range p.ReleaseTunnel(smContext) {
		if res.Status != smf_context.SessionReleaseSuccess {
			smContext.Log.Warnf("Delete PFCP session of failed PDU Session Establishment: %v", res.Err)
		}
	}
}

func n1n2TransferProblemCause(err error) string {
	var apiErr openapi.GenericOpenAPIError
	if !errors.As(err, &apiErr) {
		return ""
	}
	transferErr, ok := apiErr.Model().(Comm.N1N2MessageTransferError)
	if !ok || transferErr.ProblemDetails == nil {
		return ""
	}
	return transferErr.ProblemDetails.Cause
}

// TS 23.502 V17.15.0, 4.3.3.2 step 8 and 4.4.1.3: use N4 modification
// to steer downlink traffic to the new AN endpoint. The PDRs are unchanged.
func (p *Processor) updateDownlinkTunnel(sm *smf_context.SMContext, ip net.IP, teid uint32) error {
	tunnel := sm.Tunnel
	if tunnel.ANInformation.IPAddress.Equal(ip) && tunnel.ANInformation.TEID == teid {
		return nil
	}
	// TS 29.244 V17.10.0 Table 8.2.56-1: select GTP-U/UDP by address family.
	header := &pfcptype.OuterHeaderCreation{
		OuterHeaderCreationDescription: pfcptype.OuterHeaderCreationGtpUUdpIpv4,
		Ipv4Address:                    ip.To4(), Teid: teid,
	}
	if header.Ipv4Address == nil {
		header.OuterHeaderCreationDescription = pfcptype.OuterHeaderCreationGtpUUdpIpv6
		header.Ipv6Address = ip.To16()
	}
	var state PFCPState
	var localTargets []*smf_context.ForwardingParameters
	for _, path := range tunnel.DataPathPool {
		if !path.Activated {
			continue
		}
		node := path.FirstDPNode
		far := node.DownLinkTunnel.PDR.FAR
		// TS 29.244 V17.10.0 Table 7.5.2.3-2: re-creating a FAR after a split
		// needs the current peer F-TEID. Keep its local parameters in sync
		// on acceptance even while the FAR is absent from the UPF.
		localTargets = append(localTargets, far.ForwardingParameters)

		// TS 29.244 V17.10.0, 6.3.3.3: the UPF rejects updates for unknown
		// rules. A split may remove this FAR while the primary path stays active.
		if !far.Installed {
			continue
		}
		if state.upf != nil && state.upf != node.UPF {
			return errors.New("multiple AN UPFs for downlink tunnel")
		}
		state.upf = node.UPF
		state.farList = append(state.farList, &smf_context.FAR{
			FARID: far.FARID, State: smf_context.RULE_UPDATE,
			ForwardingParameters: &smf_context.ForwardingParameters{OuterHeaderOnly: true, OuterHeaderCreation: header},
		})
	}
	if len(state.farList) == 0 {
		return errors.New("no active downlink for tunnel update")
	}
	// TS 29.244 V17.10.0, 6.3.3.2-3: rejection leaves the old rules installed.
	// Send temporary FARs and commit the endpoint only on acceptance.
	previous := sm.State()
	sm.SetState(smf_context.PFCPModification)
	defer sm.SetState(previous)
	rsp, err := p.sendSessionModificationRequest(sm, &state)
	if err != nil {
		return err
	}
	cause, err := rsp.Cause.Cause()
	if err != nil {
		return err
	}
	if cause != ie.CauseRequestAccepted {
		return fmt.Errorf("UPF rejected downlink tunnel update: cause %d", cause)
	}
	for _, params := range localTargets {
		updated := *header
		params.OuterHeaderCreation = &updated
	}
	tunnel.ANInformation.IPAddress, tunnel.ANInformation.TEID = ip, teid
	return nil
}

// updateAnUpfPfcpSession sends ungrouped rules to the default AN UPF and
// path rules to their owning UPFs. TS 29.244 V17.10.0, 5.6.3 and 6.3.3:
// a PFCP Session Modification applies to the rules of the addressed session.
func (p *Processor) updateAnUpfPfcpSession(
	smContext *smf_context.SMContext,
	pdrList []*smf_context.PDR,
	farList []*smf_context.FAR,
	barList []*smf_context.BAR,
	qerList []*smf_context.QER,
	urrList []*smf_context.URR,
	pathRules map[string]*PFCPState,
) smf_context.PFCPSessionResponseStatus {
	defaultPath := smContext.Tunnel.DataPathPool.GetDefaultPath()
	anUPF := defaultPath.FirstDPNode
	if len(pathRules) == 0 || len(pdrList)+len(farList)+len(barList)+len(qerList)+len(urrList) != 0 {
		anState := pfcpStateForNode(pathRules, anUPF)
		anState.pdrList = append(anState.pdrList, pdrList...)
		anState.farList = append(anState.farList, farList...)
		anState.barList = append(anState.barList, barList...)
		anState.qerList = append(anState.qerList, qerList...)
		anState.urrList = append(anState.urrList, urrList...)
	}
	anState := pathRules[anUPF.GetNodeIP()]
	if len(pathRules) != 1 || anState == nil {
		if !p.sendInRounds(smContext, pathRules, func(_ string, state *PFCPState, resChan chan SendPfcpResult) {
			go p.modifyExistingPfcpSession(smContext, state, resChan, "")
		}).success {
			return smf_context.SessionUpdateFailed
		}
		return p.addULCLAfterModification(smContext)
	}
	response, err := p.sendSessionModificationRequest(smContext, anState)
	if err != nil {
		logger.PduSessLog.Warnf("Sending PFCP Session Modification Request to AN UPF error: %+v", err)
		return smf_context.SessionUpdateFailed
	}
	cause, err := response.Cause.Cause()
	if err != nil || cause != ie.CauseRequestAccepted {
		logger.PduSessLog.Warnf(
			"Received PFCP Session Modification Not Accepted Response from AN UPF: cause=%d err=%v",
			cause, err,
		)
		return smf_context.SessionUpdateFailed
	}

	logger.PduSessLog.Info("Received PFCP Session Modification Accepted Response from AN UPF")
	return p.addULCLAfterModification(smContext)
}

// addULCLAfterModification adds the PSA and the ULCL of a session that has an
// uplink classifier to set up, once its AN UPF accepted a modification.
func (p *Processor) addULCLAfterModification(smContext *smf_context.SMContext) smf_context.PFCPSessionResponseStatus {
	if smf_context.GetSelf().ULCLSupport && smContext.BPManager != nil {
		if smContext.BPManager.BPStatus == smf_context.UnInitialized {
			logger.PfcpLog.Infoln("Add PSAAndULCL")
			if err := p.AddPDUSessionAnchorAndULCL(smContext); err != nil {
				logger.PfcpLog.Error(err)
				return smf_context.SessionUpdateFailed
			}
		}
	}

	return smf_context.SessionUpdateSuccess
}

// addSplitPathRules collects the rules at the UPFs after the access nodes
// when a split starts or ends. The caller collects the access rules in the
// same map, since a UPF may be the first node of one path and later in another.
func addSplitPathRules(rules map[string]*PFCPState, tunnel, dcTunnel *smf_context.UPTunnel, split bool) {
	dcState, tunnelState := smf_context.RULE_INITIAL, smf_context.RULE_REMOVE
	if !split {
		dcState, tunnelState = smf_context.RULE_REMOVE, smf_context.RULE_INITIAL
	}
	for _, dataPath := range dcTunnel.DataPathPool {
		if dataPath.Activated && dataPath.FirstDPNode.DownLinkTunnel.PDR.Precedence != 255 {
			addPathRules(rules, dataPath, dcState, true)
		}
	}
	for _, dataPath := range tunnel.DataPathPool {
		if dataPath.Activated && dataPath.FirstDPNode.DownLinkTunnel.PDR.Precedence != 255 {
			addPathRules(rules, dataPath, tunnelState, false)
		}
	}
}

// addQoSMobilityRules changes the rules for the requested QFIs at each
// involved UPF (TS 23.502 V17.15.0 §4.14.1 step 3 and TS 29.244 V17.10.0
// §5.6.3). The original uplink rules stay installed. The transferred flows
// use the secondary uplink and downlink until they return to the master.
func addQoSMobilityRules(rules map[string]*PFCPState, master, secondary *smf_context.UPTunnel,
	qfis map[uint8]bool, split bool,
) {
	masterState, secondaryState := smf_context.RULE_REMOVE, smf_context.RULE_INITIAL
	if !split {
		masterState, secondaryState = smf_context.RULE_INITIAL, smf_context.RULE_REMOVE
	}
	for _, path := range master.DataPathPool {
		if !path.CarriesSplitQFI(qfis) {
			continue
		}
		node := path.FirstDPNode
		dl := node.DownLinkTunnel.PDR
		dl.State, dl.FAR.State = masterState, masterState
		state := pfcpStateForNode(rules, node)
		state.addPDRs(dl)
		if split {
			state.urrList = append(state.urrList, dl.URR...)
		}
		addPathRules(rules, path, masterState, false)
	}
	for _, path := range secondary.DataPathPool {
		if !path.CarriesSplitQFI(qfis) {
			continue
		}
		node := path.FirstDPNode
		state := pfcpStateForNode(rules, node)
		for _, pdr := range []*smf_context.PDR{node.DownLinkTunnel.PDR, node.UpLinkTunnel.PDR} {
			pdr.State, pdr.FAR.State = secondaryState, secondaryState
			if split {
				pdr.FAR.ApplyAction = pfcptype.ApplyAction{Forw: true}
				state.urrList = append(state.urrList, pdr.URR...)
			}
			state.addPDRs(pdr)
		}
		addPathRules(rules, path, secondaryState, true)
	}
}

// masterAccessNodes are the access nodes whose downlink rules forward to the
// master bearer: those of the active paths, but for the flows moved to the
// secondary bearer, whose downlink rules there the split removed.
func masterAccessNodes(smContext *smf_context.SMContext) []*smf_context.DataPathNode {
	var moved map[uint8]bool
	if smContext.NrdcIndicator {
		moved = smContext.DCTunnel.SplitQFIs()
	}
	var nodes []*smf_context.DataPathNode
	for _, path := range smContext.Tunnel.DataPathPool {
		if path.Activated && !path.CarriesSplitQFI(moved) {
			nodes = append(nodes, path.FirstDPNode)
		}
	}
	return nodes
}

// secondaryAccessNodes are the access nodes whose downlink rules forward to the
// secondary bearer.
func secondaryAccessNodes(smContext *smf_context.SMContext) []*smf_context.DataPathNode {
	if !smContext.NrdcIndicator {
		return nil
	}
	var nodes []*smf_context.DataPathNode
	for _, path := range smContext.DCTunnel.DataPathPool {
		if _, ok := path.SplitQFI(); ok {
			nodes = append(nodes, path.FirstDPNode)
		}
	}
	return nodes
}

func pfcpStateForNode(rules map[string]*PFCPState, node *smf_context.DataPathNode) *PFCPState {
	ip := node.GetNodeIP()
	state := rules[ip]
	if state == nil {
		state = &PFCPState{upf: node.UPF}
		rules[ip] = state
	}
	return state
}

// addPathRules adds to rules, by UPF, the rules of the UPFs of dataPath after
// its AN UPF, set to state: their downlink PDR and FAR, their uplink ones too
// with uplink, and the QERs and URRs of those.
func addPathRules(
	rules map[string]*PFCPState, dataPath *smf_context.DataPath, state smf_context.RuleState, uplink bool,
) {
	for node := dataPath.FirstDPNode.Next(); node != nil; node = node.Next() {
		target := pfcpStateForNode(rules, node)
		pdrs := []*smf_context.PDR{node.DownLinkTunnel.PDR}
		if uplink {
			pdrs = append(pdrs, node.UpLinkTunnel.PDR)
		}
		target.addPDRs(pdrs...)
		for _, pdr := range pdrs {
			pdr.State = state
			pdr.FAR.State = state
			target.qerList = append(target.qerList, pdr.QER...)
			target.urrList = append(target.urrList, pdr.URR...)
		}
	}
}

func (p *Processor) ReleaseTunnel(smContext *smf_context.SMContext) []SendPfcpResult {
	resChan := make(chan SendPfcpResult)

	deletedPfcpNode := make(map[string]bool)
	for _, dataPath := range smContext.Tunnel.DataPathPool {
		var targetNodes []*smf_context.DataPathNode
		for node := dataPath.FirstDPNode; node != nil; node = node.Next() {
			targetNodes = append(targetNodes, node)
		}
		dataPath.DeactivateTunnelAndPDR(smContext)
		for _, node := range targetNodes {
			curUPFID := node.UPF.UUID()
			if _, exist := deletedPfcpNode[curUPFID]; !exist {
				go p.deletePfcpSession(node.UPF, smContext, resChan)
				deletedPfcpNode[curUPFID] = true
			}
		}
	}

	// collect all responses
	resList := make([]SendPfcpResult, 0, len(deletedPfcpNode))
	for i := 0; i < len(deletedPfcpNode); i++ {
		resList = append(resList, <-resChan)
	}

	return resList
}

func (p *Processor) ReleaseDcTunnel(smContext *smf_context.SMContext) []SendPfcpResult {
	resChan := make(chan SendPfcpResult)

	deletedPfcpNode := make(map[string]bool)
	for _, dataPath := range smContext.DCTunnel.DataPathPool {
		var targetNodes []*smf_context.DataPathNode
		for node := dataPath.FirstDPNode; node != nil; node = node.Next() {
			targetNodes = append(targetNodes, node)
		}
		dataPath.DeactivateDcTunnelAndPDR(smContext)
		for _, node := range targetNodes {
			curUPFID, err := node.GetUPFID()
			if err != nil {
				logger.PduSessLog.Error(err)
				continue
			}
			if _, exist := deletedPfcpNode[curUPFID]; !exist {
				go p.deletePfcpSession(node.UPF, smContext, resChan)
				deletedPfcpNode[curUPFID] = true
			}
		}
	}

	resList := make([]SendPfcpResult, 0, len(deletedPfcpNode))
	for i := 0; i < len(deletedPfcpNode); i++ {
		resList = append(resList, <-resChan)
	}

	return resList
}

func (p *Processor) deletePfcpSession(
	upf *smf_context.UPF,
	smContext *smf_context.SMContext,
	resCh chan<- SendPfcpResult,
) {
	logger.PduSessLog.Infoln("Sending PFCP Session Deletion Request")
	if upf == nil {
		resCh <- SendPfcpResult{Status: smf_context.SessionReleaseFailed, Err: fmt.Errorf("nil UPF")}
		return
	}
	associationContext, err := upf.AssociationContext()
	if err != nil {
		resCh <- SendPfcpResult{Status: smf_context.SessionReleaseFailed, Err: err}
		return
	}
	nodeIP := upf.NodeID.ResolveNodeIdToIp()
	sessionContext := smContext.PFCPContext[nodeIP.String()]
	if sessionContext == nil {
		resCh <- SendPfcpResult{
			Status: smf_context.SessionReleaseFailed,
			Err:    fmt.Errorf("PFCP session context for UPF %s does not exist", nodeIP),
		}
		return
	}
	if sessionContext.RemoteSEID == 0 {
		// A concurrent association-triggered release already deleted this PFCP
		// session. Treat it as idempotent success and let the caller retry only
		// the remaining live sessions.
		resCh <- SendPfcpResult{Status: smf_context.SessionReleaseSuccess}
		return
	}
	response, err := p.requestSessionDeletion(associationContext, upf, sessionContext.LocalSEID, sessionContext.RemoteSEID)
	if err != nil {
		resCh <- SendPfcpResult{Status: smf_context.SessionReleaseFailed, Err: err}
		return
	}

	logger.PduSessLog.Info("Received PFCP Session Deletion Accepted Response")
	// The UPF has already deleted the PFCP session. Clear its remote SEID before
	// notifying the caller, and consume final reports first so subsequent SM
	// context cleanup cannot race report accounting or send a duplicate delete.
	sessionContext.ForgetRemoteSession()
	if len(response.UsageReport) != 0 {
		if err = smContext.HandleReports(response.UsageReport, upf.NodeID, ""); err != nil {
			logger.PduSessLog.Errorf("decode PFCP Session Deletion Usage Report: %v", err)
		}
	}
	resCh <- SendPfcpResult{Status: smf_context.SessionReleaseSuccess}
}

// Include rules from every classifier, including downlink-only QoS/charging.
func pfcpStateForTunnels(upf *smf_context.UPF, tunnels ...*smf_context.GTPTunnel) *PFCPState {
	state := &PFCPState{upf: upf}
	pdrs, fars := make(map[uint16]bool), make(map[uint32]bool)
	qers, urrs := make(map[uint32]bool), make(map[uint32]bool)
	for _, tunnel := range tunnels {
		for _, pdr := range tunnel.PDRs() {
			if pdrs[pdr.PDRID] {
				continue
			}
			pdrs[pdr.PDRID] = true
			state.pdrList = append(state.pdrList, pdr)
			if pdr.FAR != nil && !fars[pdr.FAR.FARID] {
				fars[pdr.FAR.FARID] = true
				state.farList = append(state.farList, pdr.FAR)
			}
			for _, qer := range pdr.QER {
				if !qers[qer.QERID] {
					qers[qer.QERID] = true
					state.qerList = append(state.qerList, qer)
				}
			}
			for _, urr := range pdr.URR {
				if !urrs[urr.URRID] {
					urrs[urr.URRID] = true
					state.urrList = append(state.urrList, urr)
				}
			}
		}
	}
	return state
}

// Match the operations encoded by BuildSessionModificationRequest. Established
// UPFs with no pending operations need neither a request nor a response waiter.
func (state *PFCPState) hasPendingChanges(c *smf_context.SMContext) bool {
	session := c.PFCPContext[state.upf.NodeID.ResolveNodeIdToIp().String()]
	if session != nil && session.RuleStateError != nil {
		return true
	}
	pending := func(ruleState smf_context.RuleState) bool {
		return ruleState != smf_context.RULE_CREATE
	}
	for _, pdr := range state.pdrList {
		if !pdr.Disabled && pending(pdr.State) {
			return true
		}
	}
	for _, far := range state.farList {
		if pending(far.State) {
			return true
		}
	}
	for _, bar := range state.barList {
		if bar.State != smf_context.RULE_CREATE {
			return true
		}
	}
	for _, qer := range state.qerList {
		if qer.State != smf_context.RULE_CREATE && qer.State != smf_context.RULE_REMOVE {
			return true
		}
	}
	for _, urr := range state.urrList {
		ruleState := c.GetUrrState(state.upf.UUID(), urr.URRID)
		if pending(ruleState) || ruleState == smf_context.RULE_QUERY {
			return true
		}
	}
	return false
}
