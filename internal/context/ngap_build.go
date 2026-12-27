package context

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/ngap/aper"
	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/smf/internal/logger"
)

const DefaultNonGBR5QI = 9

// ueAmbrToInt64 replaces the removed ngapConvert.UEAmbrToInt64 helper and
// keeps its exact conversion behavior.
func ueAmbrToInt64(modelAmbr string) int64 {
	tok := strings.Split(modelAmbr, " ")
	ambr, err := strconv.ParseFloat(tok[0], 64)
	if err != nil {
		logger.CtxLog.Warnf("Parse AMBR failed %+v", err)
		return 0
	}
	var unit float64
	switch tok[1] {
	case "bps":
		unit = 1.0
	case "Kbps":
		unit = 1000.0
	case "Mbps":
		unit = 1000000.0
	case "Gbps":
		unit = 1000000000.0
	case "Tbps":
		unit = 1000000000000.0
	default:
		unit = 1.0
	}
	return int64(ambr * unit)
}

// uplinkTNL is the UPF end of a tunnel of the session at upf: teid at the
// UPF's first N3 address, or, at a UPF that allocates the F-TEIDs (TS 29.244
// 5.5.1), the F-TEID that it chose for the PDRs that asked with chooseID.
func uplinkTNL(ctx *SMContext, upf *UPF, chooseID uint8, teid uint32) (*ngapie.UPTransportLayerInformation, error) {
	if upf.AllocatesFTEID() {
		return chosenUPFEnd(ctx, upf, chooseID)
	}
	if len(upf.N3Interfaces) == 0 {
		return nil, errors.New("no N3 interface found for UPF")
	}
	n3IP, err := upf.N3Interfaces[0].IP(ctx.SelectedPDUSessionType)
	if err != nil {
		return nil, err
	}
	teidOct := make([]byte, 4)
	binary.BigEndian.PutUint32(teidOct, teid)
	return newGTPTunnelUPTransport(n3IP, teidOct), nil
}

// chosenUPFEnd is the F-TEID that upf chose for the PDRs of the session that
// asked with chooseID (TS 29.244 5.5.3).
func chosenUPFEnd(ctx *SMContext, upf *UPF, chooseID uint8) (*ngapie.UPTransportLayerInformation, error) {
	chosen := ctx.ChosenFTEID(upf, chooseID)
	if chosen == nil {
		return nil, errors.New("the UPF has not chosen the F-TEID of the tunnel")
	}
	teidOct := make([]byte, 4)
	binary.BigEndian.PutUint32(teidOct, chosen.Teid)
	return newGTPTunnelUPTransport(chosen.Ipv4Address.To4(), teidOct), nil
}

func newGTPTunnelUPTransport(transportAddr []byte, teid []byte) *ngapie.UPTransportLayerInformation {
	return &ngapie.UPTransportLayerInformation{
		Choice: &ngapie.GTPTunnel{
			TransportLayerAddress: &ngapie.TransportLayerAddress{
				Value: aper.BitString{
					Bytes:     transportAddr,
					BitLength: uint64(len(transportAddr) * 8),
				},
			},
			GTPTEID: &ngapie.GTPTEID{Value: teid},
		},
	}
}

func buildSecurityIndication(ctx *SMContext) *ngapie.SecurityIndication {
	upSecurity := ctx.UpSecurity
	maximumDataRatePerUEForUserPlaneIntegrityProtectionForUpLink := ctx.
		MaximumDataRatePerUEForUserPlaneIntegrityProtectionForUpLink

	securityIndication := &ngapie.SecurityIndication{
		IntegrityProtectionIndication:       new(ngapie.IntegrityProtectionIndication),
		ConfidentialityProtectionIndication: new(ngapie.ConfidentialityProtectionIndication),
	}

	switch upSecurity.UpIntegr {
	case models.UpIntegrity_REQUIRED:
		securityIndication.IntegrityProtectionIndication.Value = ngapie.
			IntegrityProtectionIndicationPresentRequired
	case models.UpIntegrity_PREFERRED:
		securityIndication.IntegrityProtectionIndication.Value = ngapie.
			IntegrityProtectionIndicationPresentPreferred
	case models.UpIntegrity_NOT_NEEDED:
		securityIndication.IntegrityProtectionIndication.Value = ngapie.
			IntegrityProtectionIndicationPresentNotNeeded
	}
	switch upSecurity.UpConfid {
	case models.UpConfidentiality_REQUIRED:
		securityIndication.ConfidentialityProtectionIndication.Value = ngapie.
			ConfidentialityProtectionIndicationPresentRequired
	case models.UpConfidentiality_PREFERRED:
		securityIndication.ConfidentialityProtectionIndication.Value = ngapie.
			ConfidentialityProtectionIndicationPresentPreferred
	case models.UpConfidentiality_NOT_NEEDED:
		securityIndication.ConfidentialityProtectionIndication.Value = ngapie.
			ConfidentialityProtectionIndicationPresentNotNeeded
	}
	// Present only when Integrity Indication within the Security Indication is set to "required" or "preferred"
	integrityProtectionInd := securityIndication.IntegrityProtectionIndication.Value
	if integrityProtectionInd == ngapie.IntegrityProtectionIndicationPresentRequired ||
		integrityProtectionInd == ngapie.IntegrityProtectionIndicationPresentPreferred {
		securityIndication.MaximumIntegrityProtectedDataRateUL = new(ngapie.MaximumIntegrityProtectedDataRate)
		switch maximumDataRatePerUEForUserPlaneIntegrityProtectionForUpLink {
		case models.Smf_PDUSess_MaxIntegrityProtectedDataRate_MAX_UE_RATE:
			securityIndication.MaximumIntegrityProtectedDataRateUL.Value = ngapie.
				MaximumIntegrityProtectedDataRatePresentMaximumUERate
		case models.Smf_PDUSess_MaxIntegrityProtectedDataRate_64_KBPS:
			securityIndication.MaximumIntegrityProtectedDataRateUL.Value = ngapie.
				MaximumIntegrityProtectedDataRatePresentBitrate64kbs
		}
	}
	return securityIndication
}

// NAS (TS 24.501 Table 9.11.4.11.1) and NGAP (TS 38.413 9.3.1.52)
// use different values and order Ethernet and Unstructured differently.
func ngapPDUSessionType(selected uint8) (*ngapie.PDUSessionType, error) {
	switch selected {
	case nasie.PDUSessType_IPv4:
		return &ngapie.PDUSessionType{Value: ngapie.PDUSessionTypePresentIpv4}, nil
	case nasie.PDUSessType_IPv6:
		return &ngapie.PDUSessionType{Value: ngapie.PDUSessionTypePresentIpv6}, nil
	case nasie.PDUSessType_IPv4v6:
		return &ngapie.PDUSessionType{Value: ngapie.PDUSessionTypePresentIpv4v6}, nil
	case nasie.PDUSessType_Ethernet:
		return &ngapie.PDUSessionType{Value: ngapie.PDUSessionTypePresentEthernet}, nil
	case nasie.PDUSessType_Unstructured:
		return &ngapie.PDUSessionType{Value: ngapie.PDUSessionTypePresentUnstructured}, nil
	default:
		return nil, fmt.Errorf("invalid selected PDU session type %d", selected)
	}
}

func BuildPDUSessionResourceSetupRequestTransfer(ctx *SMContext) ([]byte, error) {
	ANUPF := ctx.Tunnel.DataPathPool.GetDefaultPath().FirstDPNode
	UpNode := ANUPF.UPF
	teidOctForSplitPDUSession := make([]byte, 4)
	binary.BigEndian.PutUint32(teidOctForSplitPDUSession, ctx.LocalULTeidForSplitPDUSession)

	ieList := []ngapie.PDUSessionResourceSetupRequestTransferIEs{}

	// PDU Session Aggregate Maximum Bit Rate
	// This IE is Conditional and shall be present when at least one NonGBR QoS flow is being setup.
	// TODO: should check if there is at least one NonGBR QoS flow
	sessRule := ctx.SelectedSessionRule()
	if sessRule == nil || sessRule.AuthSessAmbr == nil {
		return nil, fmt.Errorf("no PDU Session AMBR")
	}
	ieList = append(ieList, ngapie.PDUSessionResourceSetupRequestTransferIEs{
		PDUSessionAggregateMaximumBitRate: &ngapie.PDUSessionAggregateMaximumBitRate{
			PDUSessionAggregateMaximumBitRateDL: &ngapie.BitRate{
				Value: ueAmbrToInt64(sessRule.AuthSessAmbr.Downlink),
			},
			PDUSessionAggregateMaximumBitRateUL: &ngapie.BitRate{
				Value: ueAmbrToInt64(sessRule.AuthSessAmbr.Uplink),
			},
		},
	})

	sessionType, err := ngapPDUSessionType(ctx.SelectedPDUSessionType)
	if err != nil {
		return nil, err
	}
	n3IP, err := UpNode.N3Interfaces[0].IP(ctx.SelectedPDUSessionType)
	if err != nil {
		return nil, err
	}
	ulTNL, err := uplinkTNL(ctx, UpNode, UplinkChooseID, ctx.LocalULTeid)
	if err != nil {
		return nil, err
	}
	// UL NG-U UP TNL Information
	ieList = append(ieList, ngapie.PDUSessionResourceSetupRequestTransferIEs{ULNGUUPTNLInformation: ulTNL})
	// Additional UL NG-U UP TNL Information, the UPF end of a split of the
	// session: the SMF's TEID, or, at a UPF that allocates the F-TEIDs, the
	// F-TEID that it chose for the Traffic Endpoint of the split tunnel's
	// uplink, created with the session. A UPF that allocates the F-TEIDs but
	// has no Traffic Endpoints chooses it only at a split: then none.
	var splitULTNL *ngapie.UPTransportLayerInformation
	if !UpNode.AllocatesFTEID() {
		splitULTNL = newGTPTunnelUPTransport(n3IP, teidOctForSplitPDUSession)
	} else if ctx.ChosenFTEID(UpNode, SplitUplinkChooseID) != nil {
		if splitULTNL, err = chosenUPFEnd(ctx, UpNode, SplitUplinkChooseID); err != nil {
			return nil, err
		}
	}
	if splitULTNL != nil {
		ieList = append(ieList, ngapie.PDUSessionResourceSetupRequestTransferIEs{
			AdditionalULNGUUPTNLInformation: &ngapie.UPTransportLayerInformationList{
				List: []ngapie.UPTransportLayerInformationItem{
					{
						NGUUPTNLInformation: splitULTNL,
					},
				},
			},
		})
	}
	ieList = append(ieList, ngapie.PDUSessionResourceSetupRequestTransferIEs{
		PDUSessionType: sessionType,
	})

	// QoS Flow Setup Request List
	// use Default 5qi, arp
	authDefQos := sessRule.AuthDefQos
	qosFlowSetupRequestList := &ngapie.QosFlowSetupRequestList{
		List: []ngapie.QosFlowSetupRequestItem{
			{
				QosFlowIdentifier: &ngapie.QosFlowIdentifier{
					Value: int64(sessRule.DefQosQFI),
				},
				QosFlowLevelQosParameters: &ngapie.QosFlowLevelQosParameters{
					QosCharacteristics: &ngapie.QosCharacteristics{
						Choice: &ngapie.NonDynamic5QIDescriptor{
							FiveQI: &ngapie.FiveQI{
								Value: int64(authDefQos.Var5qi),
							},
						},
					},
					AllocationAndRetentionPriority: &ngapie.AllocationAndRetentionPriority{
						PriorityLevelARP: &ngapie.PriorityLevelARP{
							Value: int64(authDefQos.Arp.PriorityLevel),
						},
						PreEmptionCapability: &ngapie.PreEmptionCapability{
							Value: ngapie.PreEmptionCapabilityPresentShallNotTriggerPreEmption,
						},
						PreEmptionVulnerability: &ngapie.PreEmptionVulnerability{
							Value: ngapie.PreEmptionVulnerabilityPresentNotPreEmptable,
						},
					},
				},
			},
		},
	}

	for _, qosFlow := range ctx.AdditionalQosFlows {
		if qosDesc, errBuild := qosFlow.BuildNgapQosFlowSetupRequestItem(); errBuild != nil {
			return nil, fmt.Errorf("encode BuildNgapQosFlowSetupRequestItem failed: %s", errBuild)
		} else {
			qosFlowSetupRequestList.List = append(qosFlowSetupRequestList.List, qosDesc)
		}
	}

	ieList = append(ieList, ngapie.PDUSessionResourceSetupRequestTransferIEs{
		QosFlowSetupRequestList: qosFlowSetupRequestList,
	})

	// Security Indication to NG-RAN (optional) TS 38.413 9.3.1.27
	// Only over 3GPP access TS 23.501 5.10.3
	if ctx.AnType == models.AccessType_3_GPP_ACCESS && ctx.UpSecurity != nil {
		ieList = append(ieList, ngapie.PDUSessionResourceSetupRequestTransferIEs{
			SecurityIndication: buildSecurityIndication(ctx),
		})
	}

	resourceSetupRequestTransfer := ngapie.PDUSessionResourceSetupRequestTransfer{
		ProtocolIEs: &ngapie.ProtocolIEContainerPDUSessionResourceSetupRequestTransferIEs{
			List: ieList,
		},
	}

	if buf, errMarshal := ngapie.MarshalBinary(&resourceSetupRequestTransfer); errMarshal != nil {
		return nil, fmt.Errorf("encode resourceSetupRequestTransfer failed: %s", errMarshal)
	} else {
		return buf, nil
	}
}

func BuildPDUSessionResourceModifyRequestTransfer(ctx *SMContext) ([]byte, error) {
	var flows []*QoSFlow
	for _, qos := range ctx.AdditionalQosFlows {
		if qos.State == QoSFlowUnset || qos.State == QoSFlowToBeModify {
			flows = append(flows, qos)
		}
	}
	return BuildPDUSessionResourceModifyRequestForFlows(flows)
}

func BuildPDUSessionResourceModifyRequestForFlows(flows []*QoSFlow) ([]byte, error) {
	qosFlowAddOrModifyRequestList := new(ngapie.QosFlowAddOrModifyRequestList)
	for _, qos := range flows {
		item, err := qos.BuildNgapQosFlowAddOrModifyRequestItem()
		if err != nil {
			return nil, fmt.Errorf("build QoS flow add or modify request item: %w", err)
		}
		qosFlowAddOrModifyRequestList.List = append(qosFlowAddOrModifyRequestList.List, item)
	}

	// TS 38.413 9.3.4.3: the QoS Flow Add or Modify Request List is optional
	// and holds 1..maxnoofQoSFlows items. Omit it when no QoS flow is added or
	// modified instead of encoding an empty, undecodable list.
	ieList := []ngapie.PDUSessionResourceModifyRequestTransferIEs{}
	if len(qosFlowAddOrModifyRequestList.List) > 0 {
		ieList = append(ieList, ngapie.PDUSessionResourceModifyRequestTransferIEs{
			QosFlowAddOrModifyRequestList: qosFlowAddOrModifyRequestList,
		})
	}

	resourceModifyRequestTransfer := ngapie.PDUSessionResourceModifyRequestTransfer{
		ProtocolIEs: &ngapie.ProtocolIEContainerPDUSessionResourceModifyRequestTransferIEs{
			List: ieList,
		},
	}

	if buf, err := ngapie.MarshalBinary(&resourceModifyRequestTransfer); err != nil {
		return nil, fmt.Errorf("encode resourceModifyRequestTransfer failed: %s", err)
	} else {
		return buf, nil
	}
}

// BuildPDUSessionResourceModifyConfirmTransfer confirms the return of the QoS
// flows qfis to the master bearer. Its UL NG-U UP TNL Information is the UPF's
// endpoint of that bearer (TS 38.413 V17.15.0 §9.3.4.7), which the PDU Session
// Resource Setup Request gave: it also carries the flows that never moved, so
// it does not depend on the access UPFs of those that return.
func BuildPDUSessionResourceModifyConfirmTransfer(
	ctx *SMContext,
	tunnel *UPTunnel,
	localULTeid uint32,
	qfis map[uint8]bool,
) ([]byte, error) {
	qosList, _, err := modifyConfirmFlows(tunnel, qfis)
	if err != nil {
		return nil, err
	}
	ul, err := upfEndOfTunnel(ctx, tunnel.ANNode(), UplinkChooseID, localULTeid)
	if err != nil {
		return nil, err
	}
	confirmTransfer := ngapie.PDUSessionResourceModifyConfirmTransfer{
		QosFlowModifyConfirmList: qosList,
		ULNGUUPTNLInformation:    ul,
	}
	buf, err := ngapie.MarshalBinary(&confirmTransfer)
	if err != nil {
		return nil, fmt.Errorf("encode confirmTransfer failed: %s", err)
	}
	return buf, nil
}

// TS 38.413 8.2.5.2, 9.3.4.7: a split keeps the session's own tunnel in UL NG-U UP TNL
// Information, and its tunnel to the secondary node is the Additional NG-U UP TNL Information.
func BuildPDUSessionResourceModifyConfirmTransferOfASplit(ctx *SMContext, qfis map[uint8]bool) ([]byte, error) {
	qosList, nodes, err := modifyConfirmFlows(ctx.DCTunnel, qfis)
	if err != nil {
		return nil, err
	}
	owner, err := secondaryBearerUPF(nodes)
	if err != nil {
		return nil, err
	}
	ul, err := upfEndOfTunnel(ctx, ctx.Tunnel.ANNode(), UplinkChooseID, ctx.LocalULTeid)
	if err != nil {
		return nil, err
	}
	splitUL, err := upfEndOfTunnel(ctx, owner, SplitUplinkChooseID, ctx.LocalULTeidForSplitPDUSession)
	if err != nil {
		return nil, err
	}
	splitDLTeid := make([]byte, 4)
	binary.BigEndian.PutUint32(splitDLTeid, ctx.DCTunnel.ANInformation.TEID)
	confirmTransfer := ngapie.PDUSessionResourceModifyConfirmTransfer{
		QosFlowModifyConfirmList: qosList,
		ULNGUUPTNLInformation:    ul,
		AdditionalNGUUPTNLInformation: &ngapie.UPTransportLayerInformationPairList{
			List: []ngapie.UPTransportLayerInformationPairItem{{
				ULNGUUPTNLInformation: splitUL,
				DLNGUUPTNLInformation: newGTPTunnelUPTransport(ctx.DCTunnel.ANInformation.IPAddress, splitDLTeid),
			}},
		},
	}
	buf, err := ngapie.MarshalBinary(&confirmTransfer)
	if err != nil {
		return nil, fmt.Errorf("encode confirmTransfer failed: %s", err)
	}
	return buf, nil
}

// SplitUPFChoosesFTEID checks the split before sending its PFCP modifications.
func SplitUPFChoosesFTEID(tunnel *UPTunnel, qfis map[uint8]bool) (bool, error) {
	_, nodes, err := modifyConfirmFlows(tunnel, qfis)
	if err != nil {
		return false, err
	}
	owner, err := secondaryBearerUPF(nodes)
	if err != nil {
		return false, err
	}
	return owner.UPF.AllocatesFTEID(), nil
}

// modifyConfirmFlows gives the flows moved by an indication, the only ones that
// it confirms (TS 38.413 V17.15.0 §8.2.5.2 and §9.3.4.7), and the access nodes
// of their paths in tunnel.
func modifyConfirmFlows(
	tunnel *UPTunnel, qfis map[uint8]bool,
) (*ngapie.QosFlowModifyConfirmList, []*DataPathNode, error) {
	var nodes []*DataPathNode
	confirmed := make(map[uint8]bool)
	for _, path := range tunnel.DataPathPool {
		qfi, ok := path.SplitQFI()
		if !ok || !qfis[qfi] {
			continue
		}
		nodes = append(nodes, path.FirstDPNode)
		confirmed[qfi] = true
	}
	if len(confirmed) == 0 || len(confirmed) != len(qfis) {
		return nil, nil, fmt.Errorf("missing data path for one or more requested QoS flows")
	}
	qosList := new(ngapie.QosFlowModifyConfirmList)
	for _, qfi := range slices.Sorted(maps.Keys(confirmed)) {
		qosList.List = append(qosList.List, ngapie.QosFlowModifyConfirmItem{
			QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: int64(qfi)},
		})
	}
	return qosList, nodes, nil
}

// secondaryBearerUPF is the access UPF of the flows on the secondary bearer.
// The confirmation advertises one UL endpoint for it, so nodes, those of all
// its flows, must be at the same UPF.
func secondaryBearerUPF(nodes []*DataPathNode) (*DataPathNode, error) {
	for _, node := range nodes[1:] {
		if node.GetNodeIP() != nodes[0].GetNodeIP() {
			return nil, fmt.Errorf("multiple access UPFs for the QoS flows of the secondary bearer")
		}
	}
	return nodes[0], nil
}

// upfEndOfTunnel is the UPF's end of tunnel, at its AN UPF, with the TEID
// localULTeid; or, at a UPF that allocates the F-TEIDs, the F-TEID that it
// chose for the PDRs that asked with chooseID.
func upfEndOfTunnel(
	ctx *SMContext, anUPF *DataPathNode, chooseID uint8, localULTeid uint32,
) (*ngapie.UPTransportLayerInformation, error) {
	if anUPF == nil {
		return nil, fmt.Errorf("no data path for the UL NG-U UP TNL Information")
	}
	if anUPF.UPF.AllocatesFTEID() {
		return chosenUPFEnd(ctx, anUPF.UPF, chooseID)
	}
	// TS 38.413 V17.15.0 §8.2.5.2 and §9.3.4.7: the confirmation names
	// the UPF's NG-U endpoint. Select N3 by DNN as the uplink PDR does.
	iface := anUPF.UPF.GetInterface(models.Nrf_NFMgmt_UPInterfaceType_N3, ctx.Dnn)
	if iface == nil {
		return nil, fmt.Errorf("UPF %s has no N3 interface for DNN %q", anUPF.GetNodeIP(), ctx.Dnn)
	}
	n3IP, err := iface.IP(ctx.SelectedPDUSessionType)
	if err != nil {
		return nil, err
	}
	teidOct := make([]byte, 4)
	binary.BigEndian.PutUint32(teidOct, localULTeid)
	return newGTPTunnelUPTransport(n3IP, teidOct), nil
}

// TS 38.413 9.3.4.9
func BuildPathSwitchRequestAcknowledgeTransfer(ctx *SMContext) ([]byte, error) {
	ANUPF := ctx.Tunnel.DataPathPool.GetDefaultPath().FirstDPNode
	UpNode := ANUPF.UPF

	pathSwitchRequestAcknowledgeTransfer := ngapie.PathSwitchRequestAcknowledgeTransfer{}

	// UL NG-U UP TNL Information(optional) TS 38.413 9.3.2.2
	if ulTNL, err := uplinkTNL(ctx, UpNode, UplinkChooseID, ANUPF.UpLinkTunnel.TEID); err != nil {
		return nil, err
	} else {
		pathSwitchRequestAcknowledgeTransfer.ULNGUUPTNLInformation = ulTNL
	}

	// Received UP security policy mismatch from SMF locally stored TS 33.501 6.6.1
	// Security Indication(optional) TS 38.413 9.3.1.27
	if !ctx.UpSecurityFromPathSwitchRequestSameAsLocalStored {
		pathSwitchRequestAcknowledgeTransfer.SecurityIndication = buildSecurityIndication(ctx)
	}

	// Additional DL NG-U UP TNL Information(optional) TS 38.413 9.3.4.9
	if ctx.NrdcIndicator {
		dcANUPF := ctx.DCTunnel.ANNode()
		if dcANUPF == nil {
			return nil, errors.New("no data path of the split tunnel")
		}
		dcDlTeidOct := make([]byte, 4)
		binary.BigEndian.PutUint32(dcDlTeidOct, ctx.DCTunnel.ANInformation.TEID)

		ieExtensions := new(ngapie.ProtocolExtensionContainerPathSwitchRequestAcknowledgeTransferExtIEs)
		pathSwitchRequestAcknowledgeTransfer.IEExtensions = ieExtensions

		if dcULTNL, err := uplinkTNL(ctx, dcANUPF.UPF, SplitUplinkChooseID, dcANUPF.UpLinkTunnel.TEID); err != nil {
			return nil, err
		} else {
			ieExtensions.List = append(ieExtensions.List, ngapie.PathSwitchRequestAcknowledgeTransferExtIEs{
				Id: &ngapie.ProtocolExtensionID{
					Value: ngapie.ProtocolIEIDAdditionalNGUUPTNLInformation,
				},
				Criticality: &ngapie.Criticality{
					Value: ngapie.CriticalityPresentIgnore,
				},
				AdditionalNGUUPTNLInformation: &ngapie.UPTransportLayerInformationPairList{
					List: []ngapie.UPTransportLayerInformationPairItem{
						{
							ULNGUUPTNLInformation: dcULTNL,
							DLNGUUPTNLInformation: newGTPTunnelUPTransport(
								ctx.DCTunnel.ANInformation.IPAddress, dcDlTeidOct),
						},
					},
				},
			})
		}
	}

	if buf, err := ngapie.MarshalBinary(&pathSwitchRequestAcknowledgeTransfer); err != nil {
		return nil, err
	} else {
		return buf, nil
	}
}

// TS 38.413 9.3.4.22
func BuildPDUSessionResourceModifyIndicationUnsuccessfulTransfer(cause ngapie.CauseAlt) ([]byte, error) {
	transfer := ngapie.PDUSessionResourceModifyIndicationUnsuccessfulTransfer{
		Cause: &ngapie.Cause{
			Choice: cause,
		},
	}
	return ngapie.MarshalBinary(&transfer)
}

func BuildPathSwitchRequestUnsuccessfulTransfer(cause ngapie.CauseAlt) (buf []byte, err error) {
	pathSwitchRequestUnsuccessfulTransfer := ngapie.PathSwitchRequestUnsuccessfulTransfer{
		Cause: &ngapie.Cause{
			Choice: cause,
		},
	}

	buf, err = ngapie.MarshalBinary(&pathSwitchRequestUnsuccessfulTransfer)
	if err != nil {
		return nil, err
	}
	return
}

func BuildPDUSessionResourceReleaseCommandTransfer(ctx *SMContext) (buf []byte, err error) {
	resourceReleaseCommandTransfer := ngapie.PDUSessionResourceReleaseCommandTransfer{
		Cause: &ngapie.Cause{
			Choice: &ngapie.CauseNas{
				Value: ngapie.CauseNasPresentNormalRelease,
			},
		},
	}
	buf, err = ngapie.MarshalBinary(&resourceReleaseCommandTransfer)
	if err != nil {
		return nil, err
	}
	return
}

func BuildHandoverCommandTransfer(ctx *SMContext) ([]byte, error) {
	handoverCommandTransfer := ngapie.HandoverCommandTransfer{}

	switch ctx.DLForwardingType {
	case IndirectForwarding:
		ANUPF := ctx.Tunnel.DataPathPool.GetDefaultPath().FirstDPNode
		UpNode := ANUPF.UPF
		teidOct := make([]byte, 4)
		binary.BigEndian.PutUint32(teidOct, ctx.IndirectForwardingTunnel.FirstDPNode.UpLinkTunnel.TEID)

		// The F-TEID that a UPF which allocates them chose for the forwarding
		// tunnel, in its answer (TS 23.502 4.9.1.3.2 step 11f).
		if UpNode.AllocatesFTEID() {
			fteid := ctx.IndirectForwardingTunnel.FirstDPNode.UpLinkTunnel.PDR.PDI.LocalFTeid
			if fteid.Ch {
				return nil, errors.New("the UPF has not chosen the F-TEID of the indirect forwarding tunnel")
			}
			binary.BigEndian.PutUint32(teidOct, fteid.Teid)
			handoverCommandTransfer.DLForwardingUPTNLInformation = newGTPTunnelUPTransport(fteid.Ipv4Address.To4(), teidOct)
		} else if n3IP, err := UpNode.N3Interfaces[0].IP(ctx.SelectedPDUSessionType); err != nil {
			return nil, err
		} else {
			handoverCommandTransfer.DLForwardingUPTNLInformation = newGTPTunnelUPTransport(n3IP, teidOct)
		}
	case DirectForwarding:
		handoverCommandTransfer.DLForwardingUPTNLInformation = ctx.DLDirectForwardingTunnel
	}

	if len(ctx.QosFlowsToBeForwarded) > 0 {
		qosFlowList := make([]ngapie.QosFlowToBeForwardedItem, 0, len(ctx.QosFlowsToBeForwarded))
		for _, qfi := range ctx.QosFlowsToBeForwarded {
			qosFlowList = append(qosFlowList, ngapie.QosFlowToBeForwardedItem{
				QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: qfi},
			})
		}
		handoverCommandTransfer.QosFlowToBeForwardedList = &ngapie.QosFlowToBeForwardedList{
			List: qosFlowList,
		}
	}

	if buf, err := ngapie.MarshalBinary(&handoverCommandTransfer); err != nil {
		return nil, err
	} else {
		return buf, nil
	}
}
