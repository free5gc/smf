package context

import (
	"encoding/binary"
	"errors"
	"fmt"

	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

func strNgapCause(cause *ngapie.Cause) string {
	ret := ""
	switch c := cause.Choice.(type) {
	case *ngapie.CauseRadioNetwork:
		ret = fmt.Sprintf("Cause by RadioNetwork[%d]", c.Value)
	case *ngapie.CauseTransport:
		ret = fmt.Sprintf("Cause by Transport[%d]", c.Value)
	case *ngapie.CauseNas:
		ret = fmt.Sprintf("Cause by NAS[%d]", c.Value)
	case *ngapie.CauseProtocol:
		ret = fmt.Sprintf("Cause by Protocol[%d]", c.Value)
	case *ngapie.CauseMisc:
		ret = fmt.Sprintf("Cause by Protocol[%d]", c.Value)
	case *ngapie.ProtocolIESingleContainerCauseExtIEs:
		ret = fmt.Sprintf("Cause by Protocol[%v]", c)
	default:
		ret = "Cause [unspecific]"
	}

	return ret
}

// gtpTunnelFromUPTransport returns the GTPTunnel choice of an
// UPTransportLayerInformation, or nil if another choice is present.
func gtpTunnelFromUPTransport(upInfo *ngapie.UPTransportLayerInformation) *ngapie.GTPTunnel {
	if upInfo == nil {
		return nil
	}
	if tunnel, ok := upInfo.Choice.(*ngapie.GTPTunnel); ok {
		return tunnel
	}
	return nil
}

func HandlePDUSessionResourceSetupResponseTransfer(b []byte, ctx *SMContext) error {
	resourceSetupResponseTransfer := ngapie.PDUSessionResourceSetupResponseTransfer{}

	err := ngapie.UnmarshalBinary(b, &resourceSetupResponseTransfer)
	if err != nil {
		return err
	}

	QosFlowPerTNLInformation := resourceSetupResponseTransfer.DLQosFlowPerTNLInformation
	var DCQosFlowPerTNLInformationItem ngapie.QosFlowPerTNLInformationItem
	DCQosFlowPerTNLInformation := resourceSetupResponseTransfer.AdditionalDLQosFlowPerTNLInformation
	if DCQosFlowPerTNLInformation != nil && len(DCQosFlowPerTNLInformation.List) > 0 {
		ctx.NrdcIndicator = true
		DCQosFlowPerTNLInformationItem = DCQosFlowPerTNLInformation.List[0]
	}

	GTPTunnel := gtpTunnelFromUPTransport(QosFlowPerTNLInformation.UPTransportLayerInformation)
	if GTPTunnel == nil {
		return errors.New("resourceSetupResponseTransfer.QosFlowPerTNLInformation.UPTransportLayerInformation.Choice")
	}
	DCGTPTunnel := &ngapie.GTPTunnel{}
	if ctx.NrdcIndicator {
		DCGTPTunnel = gtpTunnelFromUPTransport(
			DCQosFlowPerTNLInformationItem.QosFlowPerTNLInformation.UPTransportLayerInformation)
		if DCGTPTunnel == nil {
			return errors.New(
				"resourceSetupResponseTransfer.AdditionalQosFlowPerTNLInformation." +
					"QosFlowPerTNLInformation.UPTransportLayerInformation.Choice")
		}
	}

	ctx.Tunnel.UpdateANInformation(
		GTPTunnel.TransportLayerAddress.Value.Bytes,
		binary.BigEndian.Uint32(GTPTunnel.GTPTEID.Value))
	if ctx.NrdcIndicator {
		ctx.DCTunnel.UpdateANInformation(
			DCGTPTunnel.TransportLayerAddress.Value.Bytes,
			binary.BigEndian.Uint32(DCGTPTunnel.GTPTEID.Value))
	}

	ctx.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATED
	for _, qos := range ctx.AdditionalQosFlows {
		qos.State = QoSFlowSet
	}
	if failedList := resourceSetupResponseTransfer.QosFlowFailedToSetupList; failedList != nil {
		for _, item := range failedList.List {
			qfi := uint8(item.QosFlowIdentifier.Value)
			logger.PduSessLog.Warnf("PDU Session Resource Setup QFI[%d] %s", qfi, strNgapCause(item.Cause))
			if qosFlow, ok := ctx.AdditionalQosFlows[qfi]; ok {
				qosFlow.State = QoSFlowUnset
			}
			ctx.recordFailedQosFlow(qfi, false)
		}
	}
	return nil
}

func HandlePDUSessionResourceModifyResponseTransfer(b []byte, ctx *SMContext) error {
	resourceModifyResponseTransfer := ngapie.PDUSessionResourceModifyResponseTransfer{}

	err := ngapie.UnmarshalBinary(b, &resourceModifyResponseTransfer)
	if err != nil {
		return err
	}

	ctx.recordPolicyAllocationResponse(&resourceModifyResponseTransfer)

	if DLInfo := resourceModifyResponseTransfer.DLNGUUPTNLInformation; DLInfo != nil {
		if GTPTunnel := gtpTunnelFromUPTransport(DLInfo); GTPTunnel != nil {
			ctx.Tunnel.UpdateANInformation(
				GTPTunnel.TransportLayerAddress.Value.Bytes,
				binary.BigEndian.Uint32(GTPTunnel.GTPTEID.Value))
		}
	}

	if qosInfoList := resourceModifyResponseTransfer.QosFlowAddOrModifyResponseList; qosInfoList != nil {
		for _, item := range qosInfoList.List {
			qfi := uint8(item.QosFlowIdentifier.Value)
			if qosFlow, ok := ctx.AdditionalQosFlows[qfi]; ok {
				qosFlow.State = QoSFlowSet
				qosFlow.previousQoSProfile = nil
			} else {
				logger.PduSessLog.Warnf("PDU Session Resource Modify QFI[%d] not found in AdditionalQosFlows", qfi)
			}
		}
	}

	if qosFailedInfoList := resourceModifyResponseTransfer.QosFlowFailedToAddOrModifyList; qosFailedInfoList != nil {
		for _, item := range qosFailedInfoList.List {
			qfi := uint8(item.QosFlowIdentifier.Value)
			logger.PduSessLog.Warnf("PDU Session Resource Modify QFI[%d] %s",
				qfi, strNgapCause(item.Cause))

			modification := false
			if qosFlow, ok := ctx.AdditionalQosFlows[qfi]; ok {
				// An established QoS flow whose modification failed is kept by the AN with its
				// previous parameters, so they are restored (TS 29.512 clause 4.2.4.15).
				if modification = qosFlow.State == QoSFlowToBeModify; modification {
					ctx.restoreQosFlow(qosFlow)
				} else {
					qosFlow.State = QoSFlowUnset
				}
			} else {
				logger.PduSessLog.Warnf("PDU Session Resource Modify QFI[%d] not found in AdditionalQosFlows", qfi)
			}
			ctx.recordFailedQosFlow(qfi, modification)
		}
	}

	return nil
}

// HandlePDUSessionResourceModifyUnsuccessfulTransfer handles the rejection by the AN of a whole PDU
// session resource modification (TS 38.413 clause 8.2.3.3). None of the QoS flows of the PDU
// Session Resource Modify Request, selected as BuildPDUSessionResourceModifyRequestTransfer does,
// is added or modified: an established QoS flow is kept by the AN with its previous parameters,
// which are restored, and a new QoS flow is not set up (TS 38.413 clause 8.2.3.2).
func HandlePDUSessionResourceModifyUnsuccessfulTransfer(b []byte, ctx *SMContext) error {
	resourceModifyUnsuccessfulTransfer := ngapie.PDUSessionResourceModifyUnsuccessfulTransfer{}

	// The AN rejected the modification whatever the transfer holds.
	for qfi, qosFlow := range ctx.AdditionalQosFlows {
		switch qosFlow.State {
		case QoSFlowToBeModify:
			ctx.restoreQosFlow(qosFlow)
			ctx.recordFailedQosFlow(qfi, true)
		case QoSFlowUnset:
			ctx.recordFailedQosFlow(qfi, false)
		}
	}

	if err := ngapie.UnmarshalBinary(b, &resourceModifyUnsuccessfulTransfer); err != nil {
		return err
	}
	if cause := resourceModifyUnsuccessfulTransfer.Cause; cause != nil {
		logger.PduSessLog.Warnf("PDU Session Resource Modify Unsuccessful: %s", strNgapCause(cause))
	}
	return nil
}

// HandlePDUSessionResourceModifyIndicationTransfer identifies the QFIs moving
// between the master and secondary bearers (TS 23.502 V17.15.0 §4.14.1,
// steps 1–5 and TS 38.413 V17.15.0 §8.2.5.2 and §9.3.4.6). Each bearer
// endpoint applies to its own Associated QoS Flow List. This implementation
// supports adding or removing one secondary bearer.
func HandlePDUSessionResourceModifyIndicationTransfer(b []byte, ctx *SMContext) (map[uint8]bool, error) {
	var transfer ngapie.PDUSessionResourceModifyIndicationTransfer
	if err := ngapie.UnmarshalBinary(b, &transfer); err != nil {
		return nil, err
	}

	master := associatedQFIs(transfer.DLQosFlowPerTNLInformation)
	additional := transfer.AdditionalDLQosFlowPerTNLInformation
	if ctx.NrdcIndicator {
		if additional != nil {
			return nil, errors.New("modifying an existing secondary bearer is unsupported")
		}
		moved := ctx.DCTunnel.SplitQFIs()
		if len(moved) == 0 {
			return nil, errors.New("no QoS flow to return from the secondary bearer")
		}
		for qfi := range moved {
			if !master[qfi] {
				return nil, fmt.Errorf("QFI %d on the secondary bearer is missing from the master bearer", qfi)
			}
		}
		return moved, nil
	}

	if additional == nil || len(additional.List) != 1 {
		return nil, errors.New("exactly one additional bearer is needed to start a split")
	}
	secondary := additional.List[0].QosFlowPerTNLInformation
	moved := associatedQFIs(secondary)
	for qfi := range moved {
		if master[qfi] {
			return nil, fmt.Errorf("QFI %d is associated with both bearers", qfi)
		}
	}
	if len(moved) == 0 {
		return nil, errors.New("no QoS flow requested for the secondary bearer")
	}
	active := ctx.Tunnel.SplitQFIs()
	for qfi := range moved {
		if !active[qfi] {
			return nil, fmt.Errorf("QFI %d has no active non-default data path on the master bearer", qfi)
		}
	}
	gtp := gtpTunnelFromUPTransport(secondary.UPTransportLayerInformation)
	if gtp == nil {
		return nil, errors.New("missing GTP tunnel for the secondary bearer")
	}
	ctx.DCTunnel.UpdateANInformation(gtp.TransportLayerAddress.Value.Bytes, binary.BigEndian.Uint32(gtp.GTPTEID.Value))
	return moved, nil
}

func associatedQFIs(info *ngapie.QosFlowPerTNLInformation) map[uint8]bool {
	qfis := make(map[uint8]bool)
	if info != nil && info.AssociatedQosFlowList != nil {
		for _, item := range info.AssociatedQosFlowList.List {
			if item.QosFlowIdentifier != nil {
				qfis[uint8(item.QosFlowIdentifier.Value)] = true
			}
		}
	}
	return qfis
}

func HandlePDUSessionResourceSetupUnsuccessfulTransfer(b []byte, ctx *SMContext) error {
	resourceSetupUnsuccessfulTransfer := ngapie.PDUSessionResourceSetupUnsuccessfulTransfer{}

	err := ngapie.UnmarshalBinary(b, &resourceSetupUnsuccessfulTransfer)
	if err != nil {
		return err
	}

	logger.PduSessLog.Warnf("PDU Session Resource Setup Unsuccessful: %s",
		strNgapCause(resourceSetupUnsuccessfulTransfer.Cause))

	ctx.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATING

	return nil
}

func HandlePathSwitchRequestTransfer(b []byte, ctx *SMContext) error {
	pathSwitchRequestTransfer := ngapie.PathSwitchRequestTransfer{}

	if err := ngapie.UnmarshalBinary(b, &pathSwitchRequestTransfer); err != nil {
		return err
	}

	GTPTunnel := gtpTunnelFromUPTransport(pathSwitchRequestTransfer.DLNGUUPTNLInformation)
	if GTPTunnel == nil {
		return errors.New("pathSwitchRequestTransfer.DLNGUUPTNLInformation.Choice")
	}

	ctx.Tunnel.UpdateANInformation(
		GTPTunnel.TransportLayerAddress.Value.Bytes,
		binary.BigEndian.Uint32(GTPTunnel.GTPTEID.Value))

	ctx.UpSecurityFromPathSwitchRequestSameAsLocalStored = true

	// Verify whether UP security in PathSwitchRequest same as SMF locally stored or not TS 33.501 6.6.1
	if ctx.UpSecurity != nil && pathSwitchRequestTransfer.UserPlaneSecurityInformation != nil {
		rcvSecurityIndication := pathSwitchRequestTransfer.UserPlaneSecurityInformation.SecurityIndication
		rcvUpSecurity := new(models.UpSecurity)
		switch rcvSecurityIndication.IntegrityProtectionIndication.Value {
		case ngapie.IntegrityProtectionIndicationPresentRequired:
			rcvUpSecurity.UpIntegr = models.UpIntegrity_REQUIRED
		case ngapie.IntegrityProtectionIndicationPresentPreferred:
			rcvUpSecurity.UpIntegr = models.UpIntegrity_PREFERRED
		case ngapie.IntegrityProtectionIndicationPresentNotNeeded:
			rcvUpSecurity.UpIntegr = models.UpIntegrity_NOT_NEEDED
		}
		switch rcvSecurityIndication.ConfidentialityProtectionIndication.Value {
		case ngapie.ConfidentialityProtectionIndicationPresentRequired:
			rcvUpSecurity.UpConfid = models.UpConfidentiality_REQUIRED
		case ngapie.ConfidentialityProtectionIndicationPresentPreferred:
			rcvUpSecurity.UpConfid = models.UpConfidentiality_PREFERRED
		case ngapie.ConfidentialityProtectionIndicationPresentNotNeeded:
			rcvUpSecurity.UpConfid = models.UpConfidentiality_NOT_NEEDED
		}

		if rcvUpSecurity.UpIntegr != ctx.UpSecurity.UpIntegr ||
			rcvUpSecurity.UpConfid != ctx.UpSecurity.UpConfid {
			ctx.UpSecurityFromPathSwitchRequestSameAsLocalStored = false

			// SMF shall support logging capabilities for this mismatch event TS 33.501 6.6.1
			logger.PduSessLog.Warnf("Received UP security policy mismatch from SMF locally stored")
		}
	}

	// If NRDC is activated
	// update the DC tunnel AN information from Additional DL QoS Flow per TNL Information at IE Extensions
	if ctx.NrdcIndicator {
		ieExtensions := pathSwitchRequestTransfer.IEExtensions
		if ieExtensions == nil {
			logger.PduSessLog.Warnf("PathSwitchRequestTransfer IEExtensions is nil when NRDC is activated")
		} else {
			for _, extIE := range ieExtensions.List {
				if extIE.Id.Value == ngapie.ProtocolIEIDAdditionalDLQosFlowPerTNLInformation {
					qosFlowInfo := extIE.AdditionalDLQosFlowPerTNLInformation.List[0]
					DCGTPTunnel := gtpTunnelFromUPTransport(
						qosFlowInfo.QosFlowPerTNLInformation.UPTransportLayerInformation)
					if DCGTPTunnel == nil {
						logger.PduSessLog.Warnf("AdditionalDLQosFlowPerTNLInformation without GTPTunnel choice")
						break
					}
					ctx.DCTunnel.UpdateANInformation(
						DCGTPTunnel.TransportLayerAddress.Value.Bytes,
						binary.BigEndian.Uint32(DCGTPTunnel.GTPTEID.Value))
					break
				}
			}
		}
	}

	return nil
}

func HandlePathSwitchRequestSetupFailedTransfer(b []byte, ctx *SMContext) error {
	pathSwitchRequestSetupFailedTransfer := ngapie.PathSwitchRequestSetupFailedTransfer{}

	err := ngapie.UnmarshalBinary(b, &pathSwitchRequestSetupFailedTransfer)
	if err != nil {
		return err
	}

	// TODO: finish handler
	return nil
}

func HandleHandoverRequiredTransfer(b []byte, ctx *SMContext) error {
	handoverRequiredTransfer := ngapie.HandoverRequiredTransfer{}
	ctx.QosFlowsToBeForwarded = nil

	err := ngapie.UnmarshalBinary(b, &handoverRequiredTransfer)
	if err != nil {
		return err
	}

	directForwardingPath := handoverRequiredTransfer.DirectForwardingPathAvailability
	if directForwardingPath != nil {
		logger.PduSessLog.Infoln("Direct Forwarding Path Available")
		ctx.DLForwardingType = DirectForwarding
	} else {
		logger.PduSessLog.Infoln("Direct Forwarding Path Unavailable")
		ctx.DLForwardingType = IndirectForwarding
	}

	return nil
}

func HandleHandoverRequestAcknowledgeTransfer(b []byte, ctx *SMContext) error {
	handoverRequestAcknowledgeTransfer := ngapie.HandoverRequestAcknowledgeTransfer{}
	ctx.QosFlowsToBeForwarded = nil

	err := ngapie.UnmarshalBinary(b, &handoverRequestAcknowledgeTransfer)
	if err != nil {
		return err
	}

	DLNGUUPGTPTunnel := gtpTunnelFromUPTransport(handoverRequestAcknowledgeTransfer.DLNGUUPTNLInformation)
	if DLNGUUPGTPTunnel == nil {
		return errors.New("handoverRequestAcknowledgeTransfer.DLNGUUPTNLInformation.Choice")
	}

	// Stored only: it becomes the session's AN tunnel at execution (TS 23.502
	// 4.9.1.3.2 step 11a, 4.9.1.3.3 step 9a), so a canceled handover leaves
	// the source's in place.
	ctx.HandoverTargetANTunnel = DLNGUUPGTPTunnel

	DLForwardingInfo := handoverRequestAcknowledgeTransfer.DLForwardingUPTNLInformation

	if DLForwardingInfo == nil {
		ctx.DLForwardingType = NoForwarding
		logger.PduSessLog.Warnf("Handle HandoverRequestAcknowledgeTransfer warned: %+v", "DL Forwarding Info not provision")
		return nil
	}

	seenQFI := make(map[int64]struct{})
	if qosFlowList := handoverRequestAcknowledgeTransfer.QosFlowSetupResponseList; qosFlowList != nil {
		for _, item := range qosFlowList.List {
			if item.QosFlowIdentifier == nil || item.DataForwardingAccepted == nil {
				continue
			}

			qfi := item.QosFlowIdentifier.Value
			if _, exists := seenQFI[qfi]; exists {
				continue
			}
			seenQFI[qfi] = struct{}{}
			ctx.QosFlowsToBeForwarded = append(ctx.QosFlowsToBeForwarded, qfi)
		}
	}

	switch ctx.DLForwardingType {
	case IndirectForwarding:
		DLForwardingGTPTunnel := gtpTunnelFromUPTransport(DLForwardingInfo)
		if DLForwardingGTPTunnel == nil {
			return errors.New("handoverRequestAcknowledgeTransfer.DLForwardingUPTNLInformation.Choice")
		}
		if err = configureIndirectForwardingTunnel(ctx, DLForwardingGTPTunnel); err != nil {
			return err
		}
	case DirectForwarding:
		ctx.DLDirectForwardingTunnel = DLForwardingInfo
	}

	return nil
}

// HandleHandoverResourceAllocationUnsuccessfulTransfer returns the cause with
// which the target NG-RAN failed to set up the PDU session for a handover.
func HandleHandoverResourceAllocationUnsuccessfulTransfer(b []byte, ctx *SMContext) (ngapie.CauseAlt, error) {
	transfer := ngapie.HandoverResourceAllocationUnsuccessfulTransfer{}
	if err := ngapie.UnmarshalBinary(b, &transfer); err != nil {
		return nil, err
	}
	ctx.Log.Warnf("Handover Resource Allocation Unsuccessful: %s", strNgapCause(transfer.Cause))
	return transfer.Cause.Choice, nil
}

// configureIndirectForwardingTunnel reserves the AN UPF for the complete local
// rule/tunnel configuration. Association Release may change the state to
// Releasing after the reservation is granted, but it must wait for finishWork
// before cleaning sessions. The unexported addPDR is safe here because the
// reservation already established this operation's right to finish.
func configureIndirectForwardingTunnel(ctx *SMContext, forwardingGTP *ngapie.GTPTunnel) error {
	if ctx.Tunnel == nil {
		return errors.New("handover has no user-plane tunnel")
	}
	defaultPath := ctx.Tunnel.DataPathPool.GetDefaultPath()
	if defaultPath == nil || defaultPath.FirstDPNode == nil || defaultPath.FirstDPNode.UPF == nil {
		return errors.New("handover has no default-path AN UPF")
	}
	originTunnel := defaultPath.FirstDPNode.UpLinkTunnel
	if originTunnel == nil || originTunnel.PDR == nil || originTunnel.PDR.PDI.LocalFTeid == nil {
		return errors.New("handover default path has no local F-TEID")
	}
	if forwardingGTP == nil || forwardingGTP.GTPTEID == nil || forwardingGTP.TransportLayerAddress == nil {
		return errors.New("handover forwarding tunnel is incomplete")
	}

	ANUPF := defaultPath.FirstDPNode.UPF
	_, finishWork, err := ANUPF.BeginSessionWork()
	if err != nil {
		return err
	}
	defer finishWork()

	// A UPF that allocates the F-TEIDs chooses the forwarding tunnel's (TS
	// 23.502 4.9.1.3.2 step 11d): the SMF allocates no TEID for it then.
	upfChooses := ANUPF.AllocatesFTEID()
	committed := false
	var teid uint32
	if !upfChooses {
		if teid, err = GenerateTEID(); err != nil {
			return err
		}
		defer func() {
			if !committed {
				ReleaseTEID(teid)
			}
		}()
	}

	indirectForwardingPDR, err := ANUPF.addPDR()
	if err != nil {
		return err
	}
	defer func() {
		if !committed {
			ANUPF.discardPDRAndFAR(indirectForwardingPDR)
		}
	}()

	if upfChooses {
		// An F-TEID of its own: no CHOOSE ID (TS 29.244 5.5.3).
		indirectForwardingPDR.PDI.LocalFTeid = &pfcptype.FTEID{Ch: true, V4: true}
	} else {
		originFTEID := originTunnel.PDR.PDI.LocalFTeid
		indirectForwardingPDR.PDI.LocalFTeid = &pfcptype.FTEID{
			V4:          originFTEID.V4,
			Teid:        teid,
			Ipv4Address: originFTEID.Ipv4Address,
		}
	}
	indirectForwardingPDR.OuterHeaderRemoval = &pfcptype.OuterHeaderRemoval{
		OuterHeaderRemovalDescription: pfcptype.OuterHeaderRemovalGtpUUdpIpv4,
	}
	indirectForwardingPDR.FAR.ApplyAction = pfcptype.ApplyAction{Forw: true}
	indirectForwardingPDR.FAR.ForwardingParameters = &ForwardingParameters{
		DestinationInterface: pfcptype.DestinationInterface{
			InterfaceValue: pfcptype.DestinationInterfaceAccess,
		},
		OuterHeaderCreation: &pfcptype.OuterHeaderCreation{
			OuterHeaderCreationDescription: pfcptype.OuterHeaderCreationGtpUUdpIpv4,
			Teid:                           binary.BigEndian.Uint32(forwardingGTP.GTPTEID.Value),
			Ipv4Address:                    forwardingGTP.TransportLayerAddress.Value.Bytes,
		},
	}

	indirectPath := NewDataPath()
	indirectPath.FirstDPNode = NewDataPathNode()
	indirectPath.FirstDPNode.UPF = ANUPF
	indirectPath.FirstDPNode.UpLinkTunnel.TEID = teid
	indirectPath.FirstDPNode.UpLinkTunnel.PDR = indirectForwardingPDR
	ctx.IndirectForwardingTunnel = indirectPath
	committed = true
	return nil
}

// ApplyHandoverTargetANTunnel makes the DL tunnel of the prepared handover's
// target the session's AN tunnel, and marks the DL FARs for update.
func (ctx *SMContext) ApplyHandoverTargetANTunnel() {
	target := ctx.HandoverTargetANTunnel
	if target == nil {
		return
	}
	ctx.Tunnel.UpdateANInformation(target.TransportLayerAddress.Value.Bytes,
		binary.BigEndian.Uint32(target.GTPTEID.Value))
	ctx.HandoverTargetANTunnel = nil
}

// RemoveIndirectForwardingTunnel releases local resources created for an
// indirect handover. It is valid during Releasing/Down because rollback must
// not depend on the failed association remaining available.
func (ctx *SMContext) RemoveIndirectForwardingTunnel() {
	path := ctx.IndirectForwardingTunnel
	if path == nil || path.FirstDPNode == nil {
		ctx.IndirectForwardingTunnel = nil
		return
	}
	node := path.FirstDPNode
	if node.UPF != nil && node.UpLinkTunnel != nil {
		node.UPF.discardPDRAndFAR(node.UpLinkTunnel.PDR)
		if node.UpLinkTunnel.TEID != 0 {
			ReleaseTEID(node.UpLinkTunnel.TEID)
		}
	}
	ctx.IndirectForwardingTunnel = nil
}
