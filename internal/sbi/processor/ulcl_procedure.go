package processor

import (
	"errors"
	"fmt"
	"net"
	"reflect"

	"github.com/free5gc/openapi/models"
	"github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/pkg/factory"
)

func (p *Processor) AddPDUSessionAnchorAndULCL(smContext *context.SMContext) (resultErr error) {
	smContext.Log.Infoln("In AddPDUSessionAnchorAndULCL")
	bpMGR := smContext.BPManager

	switch bpMGR.AddingPSAState {
	case context.ActivatingDataPath:
		bpMGR.BPStatus = context.AddingPSA
		defer func() {
			if resultErr != nil {
				bpMGR.BPStatus = context.InitializedFail
				// Exclude the failed path from later rule updates. Keep its allocations
				// and known SEIDs for PDU Session release if any UPF applied rules.
				bpMGR.ActivatingPath.Activated = false
			}
		}()
		// TS 23.502 V17.15.0 §4.3.5.4 steps 2–6 build the additional path in
		// order. TS 29.244 V17.10.0 §§6.3.2.2 and 6.3.3.2 continue the
		// procedure on acceptance of the required N4 operations.
		for {
			bpMGR.ActivatingPath = nil
			// select PSA2
			bpMGR.SelectPSA2(smContext)
			if bpMGR.ActivatingPath == nil {
				smContext.Log.Infoln("No more valid PSA2 path found, finish selection.")
				break
			}
			smContext.AllocateLocalSEIDForDataPath(bpMGR.ActivatingPath)
			// select an upf as ULCL
			if err := bpMGR.FindULCL(smContext); err != nil {
				return err
			}

			// Allocate Path PDR and TEID
			bindings, err := bpMGR.ActivatingPath.ULCLQoSBindings(smContext)
			if err != nil {
				return err
			}
			if err = bpMGR.ActivatingPath.ActivateTunnelAndPDR(smContext, 255, bindings...); err != nil {
				return err
			}
			// N1N2MessageTransfer Here

			// Establish PSA2
			if err = p.EstablishPSA2(smContext); err != nil {
				return err
			}

			EstablishRANTunnelInfo(smContext)
			// Establish ULCL
			if err = p.EstablishULCL(smContext); err != nil {
				return err
			}

			if err = p.UpdatePSA2DownLink(smContext); err != nil {
				return err
			}

			if err = p.UpdateRANAndIUPFUpLink(smContext); err != nil {
				return err
			}
		}
		if bpMGR.AddingPSAState == context.ActivatingDataPath {
			bpMGR.BPStatus = context.InitializedSuccess
		} else {
			bpMGR.BPStatus = context.AddPSASuccess
			logger.CtxLog.Infoln("[SMF] Add PSA success")
		}
		bpMGR.AddingPSAState = context.Finished
	default:
		logger.CtxLog.Warnln("unexpected status")
	}
	return nil
}

func (p *Processor) EstablishPSA2(smContext *context.SMContext) error {
	smContext.Log.Infoln("Establish PSA2")
	bpMGR := smContext.BPManager
	activatingPath := bpMGR.ActivatingPath
	ulcl := bpMGR.ULCL
	nodeAfterULCL := false
	resChan := make(chan SendPfcpResult)
	pendingUPFs := 0
	establishmentTargets := make(map[string]*PFCPState)

	for node := activatingPath.FirstDPNode; node != nil; node = node.Next() {
		if nodeAfterULCL {
			addr := net.UDPAddr{
				IP:   context.ResolveIP(node.UPF.Addr),
				Port: pfcpPeerPort,
			}

			logger.PduSessLog.Traceln("Send to upf addr: ", addr.String())

			tunnels := []*context.GTPTunnel{node.UpLinkTunnel}
			lastNode := node.Prev()
			if lastNode != nil && !reflect.DeepEqual(lastNode.UPF.NodeID, ulcl.NodeID) {
				tunnels = append(tunnels, node.DownLinkTunnel)
			}
			pfcpState := pfcpStateForTunnels(node.UPF, tunnels...)

			chgUrrList := []*context.URR{}
			for _, urr := range pfcpState.urrList {
				if urr.ReportingTrigger.HasSTART() {
					chgUrrList = append(chgUrrList, urr)
				}
			}

			// According to 32.255 5.2.2.7, Addition of additional PDU Session Anchor is a charging event
			if len(chgUrrList) != 0 {
				p.UpdateChargingSession(smContext, chgUrrList, models.Chf_ConvCharging_Trigger{
					TriggerType:     models.Chf_ConvCharging_TriggerType_ADDITION_OF_UPF,
					TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
				})
			}

			nodeIP := node.GetNodeIP()
			pendingUPFs++

			sessionContext := smContext.PFCPContext[nodeIP]
			if sessionContext == nil || sessionContext.RemoteSEID == 0 {
				establishmentTargets[nodeIP] = pfcpState
				go p.establishPfcpSession(smContext, pfcpState, resChan)
			} else {
				go p.modifyExistingPfcpSession(smContext, pfcpState, resChan, "")
			}
		} else if reflect.DeepEqual(node.UPF.NodeID, ulcl.NodeID) {
			nodeAfterULCL = true
		}
	}

	bpMGR.AddingPSAState = context.EstablishingNewPSA

	success := waitAllPfcpRsp(smContext, pendingUPFs, resChan, nil)
	close(resChan)
	if success {
		return nil
	}

	err := errors.New("could not establish additional PDU Session Anchor")
	// TS 29.244 V17.10.0 §6.3.4.2 identifies the PFCP session to delete by
	// its F-SEID. Roll back known new sessions if this phase did not modify
	// any existing ones that could now reference the new forwarding rules.
	if len(establishmentTargets) == pendingUPFs {
		if rollbackErr := p.rollbackEstablishedPfcpSessions(smContext, establishmentTargets); rollbackErr != nil {
			err = errors.Join(err, fmt.Errorf("roll back new PFCP sessions: %w", rollbackErr))
		}
	}
	return err
}

func (p *Processor) EstablishULCL(smContext *context.SMContext) error {
	logger.PduSessLog.Infoln("In EstablishULCL")

	bpMGR := smContext.BPManager
	activatingPath := bpMGR.ActivatingPath
	ulcl := bpMGR.ULCL
	resChan := make(chan SendPfcpResult)
	pendingUPFs := 0

	// find updatedUPF in activatingPath
	for curDPNode := activatingPath.FirstDPNode; curDPNode != nil; curDPNode = curDPNode.Next() {
		smContext.Log.Traceln("Current DP Node IP: ", curDPNode.UPF.NodeID.ResolveNodeIdToIp().String())

		if reflect.DeepEqual(ulcl.NodeID, curDPNode.UPF.NodeID) {
			pfcpState := pfcpStateForTunnels(ulcl, curDPNode.UpLinkTunnel, curDPNode.DownLinkTunnel)

			pendingUPFs++
			go p.modifyExistingPfcpSession(smContext, pfcpState, resChan, "")
			break
		}
	}

	bpMGR.AddingPSAState = context.EstablishingULCL
	logger.PfcpLog.Info("[SMF] Establish ULCL msg has been send")

	success := waitAllPfcpRsp(smContext, pendingUPFs, resChan, nil)
	close(resChan)
	if !success {
		return errors.New("could not configure uplink classifier")
	}
	return nil
}

func (p *Processor) UpdatePSA2DownLink(smContext *context.SMContext) error {
	logger.PduSessLog.Traceln("In UpdatePSA2DownLink")

	bpMGR := smContext.BPManager
	ulcl := bpMGR.ULCL
	activatingPath := bpMGR.ActivatingPath
	resChan := make(chan SendPfcpResult)
	pendingUPFs := 0

	for node := activatingPath.FirstDPNode; node != nil; node = node.Next() {
		lastNode := node.Prev()

		if lastNode != nil {
			if reflect.DeepEqual(lastNode.UPF.NodeID, ulcl.NodeID) {
				for _, pdr := range node.DownLinkTunnel.PDRs() {
					pdr.State, pdr.FAR.State = context.RULE_INITIAL, context.RULE_INITIAL
				}
				pfcpState := pfcpStateForTunnels(node.UPF, node.DownLinkTunnel)

				pendingUPFs++
				go p.modifyExistingPfcpSession(smContext, pfcpState, resChan, "")
				logger.PfcpLog.Info("[SMF] Update PSA2 downlink msg has been send")
				break
			}
		}
	}

	bpMGR.AddingPSAState = context.UpdatingPSA2DownLink

	success := waitAllPfcpRsp(smContext, pendingUPFs, resChan, nil)
	close(resChan)
	if !success {
		return errors.New("could not update additional PDU Session Anchor downlink")
	}
	return nil
}

func EstablishRANTunnelInfo(smContext *context.SMContext) {
	logger.PduSessLog.Traceln("In EstablishRANTunnelInfo")

	bpMGR := smContext.BPManager
	activatingPath := bpMGR.ActivatingPath

	defaultPath := smContext.Tunnel.DataPathPool.GetDefaultPath()
	defaultANUPF := defaultPath.FirstDPNode

	activatingANUPF := activatingPath.FirstDPNode

	// Uplink ANUPF In TEID
	activatingANUPF.UpLinkTunnel.TEID = defaultANUPF.UpLinkTunnel.TEID
	activatingANUPF.UpLinkTunnel.PDR.PDI.LocalFTeid.Teid = defaultANUPF.UpLinkTunnel.PDR.PDI.LocalFTeid.Teid

	// Downlink ANUPF OutTEID

	defaultANUPFDLFAR := defaultANUPF.DownLinkTunnel.PDR.FAR
	activatingANUPFDLFAR := activatingANUPF.DownLinkTunnel.PDR.FAR
	activatingANUPFDLFAR.ApplyAction = pfcptype.ApplyAction{
		Buff: false,
		Drop: false,
		Dupl: false,
		Forw: true,
		Nocp: false,
	}
	activatingANUPFDLFAR.ForwardingParameters = &context.ForwardingParameters{
		DestinationInterface: pfcptype.DestinationInterface{
			InterfaceValue: pfcptype.DestinationInterfaceAccess,
		},
		NetworkInstance: &pfcptype.NetworkInstance{
			NetworkInstance: smContext.Dnn,
			FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
		},
	}

	activatingANUPFDLFAR.State = context.RULE_INITIAL
	activatingANUPFDLFAR.ForwardingParameters.OuterHeaderCreation = new(pfcptype.OuterHeaderCreation)
	anOuterHeaderCreation := activatingANUPFDLFAR.ForwardingParameters.OuterHeaderCreation
	anOuterHeaderCreation.OuterHeaderCreationDescription = pfcptype.OuterHeaderCreationGtpUUdpIpv4
	anOuterHeaderCreation.Teid = defaultANUPFDLFAR.ForwardingParameters.OuterHeaderCreation.Teid
	anOuterHeaderCreation.Ipv4Address = defaultANUPFDLFAR.ForwardingParameters.OuterHeaderCreation.Ipv4Address
}

func (p *Processor) UpdateRANAndIUPFUpLink(smContext *context.SMContext) error {
	logger.PduSessLog.Traceln("In UpdateRANAndIUPFUpLink")
	bpMGR := smContext.BPManager
	activatingPath := bpMGR.ActivatingPath
	ulcl := bpMGR.ULCL
	resChan := make(chan SendPfcpResult)
	pendingUPFs := 0

	for curDPNode := activatingPath.FirstDPNode; curDPNode != nil; curDPNode = curDPNode.Next() {
		if reflect.DeepEqual(ulcl.NodeID, curDPNode.UPF.NodeID) {
			break
		} else {
			for _, tunnel := range []*context.GTPTunnel{curDPNode.UpLinkTunnel, curDPNode.DownLinkTunnel} {
				for _, pdr := range tunnel.PDRs() {
					pdr.State = context.RULE_INITIAL
				}
			}
			pfcpState := pfcpStateForTunnels(curDPNode.UPF, curDPNode.UpLinkTunnel, curDPNode.DownLinkTunnel)

			pendingUPFs++
			go p.modifyExistingPfcpSession(smContext, pfcpState, resChan, "")
		}
	}

	bpMGR.AddingPSAState = context.UpdatingRANAndIUPFUpLink
	success := waitAllPfcpRsp(smContext, pendingUPFs, resChan, nil)
	close(resChan)
	if !success {
		return errors.New("could not update access-side uplink for the additional PDU Session Anchor")
	}
	return nil
}
