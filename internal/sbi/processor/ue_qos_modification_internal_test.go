package processor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	pfcpMessage "github.com/wmnsk/go-pfcp/message"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/nas/message"
	"github.com/free5gc/ngap/aper"
	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	smfutil "github.com/free5gc/smf/internal/util"
	"github.com/free5gc/smf/pkg/factory"
)

const (
	ueQosModTestUPF    = "192.0.2.59"
	ueQosModTestDNN    = "internet"
	ueQosModTestQosID  = "QosId-2"
	ueQosModTestChgID  = "ChgId-2"
	ueQosModTestCPNode = "127.0.0.1"
	ueQosModTestRule   = "SessRuleId-1"
	ueQosModTestRate2M = "2000 Kbps"
	ueQosModTestRate3M = "3000 Kbps"
	ueQosModTestRate4M = "4000 Kbps"
)

// ueQosModPFCPClient records every PFCP Session Modification Request and
// answers it with cause. onRequest, when set, runs as each request arrives.
type ueQosModPFCPClient struct {
	fakeActivePFCPClient
	cause     uint8
	onRequest func()

	mu       sync.Mutex
	requests []*pfcpMessage.SessionModificationRequest
}

func (f *ueQosModPFCPClient) SendSessionModificationRequest(
	_ context.Context, request *pfcpMessage.SessionModificationRequest, _ *net.UDPAddr, localSEID uint64,
) (*pfcpMessage.SessionModificationResponse, error) {
	f.mu.Lock()
	f.requests = append(f.requests, request)
	f.mu.Unlock()
	if f.onRequest != nil {
		f.onRequest()
	}
	return pfcpMessage.NewSessionModificationResponse(0, 0, localSEID, request.Sequence(), 0,
		ie.NewCause(f.cause)), nil
}

func (f *ueQosModPFCPClient) sent() []*pfcpMessage.SessionModificationRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*pfcpMessage.SessionModificationRequest(nil), f.requests...)
}

// newUEQosModTestSession builds an established PDU session (default data path
// installed in the UPF, AN tunnel known) whose PCF answers the UE-requested
// modification with a new PCC rule: QFI 2, two bidirectional packet filters
// and flow-level offline charging.
func newUEQosModTestSession(t *testing.T, pfcpClient ActivePFCPClient) (*Processor, *smf_context.SMContext) {
	t.Helper()
	config := &factory.Config{
		Info: &factory.Info{Description: "UE-requested QoS flow N4 regression"},
		Configuration: &factory.Configuration{
			Sbi:   &factory.Sbi{},
			PFCP:  &factory.PFCP{ExternalAddr: ueQosModTestCPNode, NodeID: ueQosModTestCPNode},
			T3591: &factory.TimerValue{Enable: false},
			UserPlaneInformation: factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"GNodeB": {Type: "AN"},
					"UPF1": {
						Type: "UPF", NodeID: ueQosModTestUPF, Addr: ueQosModTestUPF,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{{
							SNssai: &models.Snssai{Sst: 1, Sd: "010203"},
							DnnUpfInfoList: []*factory.DnnUpfInfoItem{{
								Dnn: ueQosModTestDNN, Pools: []*factory.UEIPPool{{Cidr: "10.61.0.0/16"}},
							}},
						}},
						InterfaceUpfInfoList: []*factory.InterfaceUpfInfoItem{{
							InterfaceType: "N3", Endpoints: []string{ueQosModTestUPF},
							NetworkInstances: []string{ueQosModTestDNN},
						}},
					},
				},
				Links: []*factory.UPLink{{A: "GNodeB", B: "UPF1"}},
			},
		},
	}
	require.NoError(t, smf_context.InitSmfContext(config))
	oldConfig := factory.SmfConfig
	factory.SmfConfig = config
	t.Cleanup(func() { factory.SmfConfig = oldConfig })
	for _, node := range smf_context.GetUserPlaneInformation().UPFs {
		node.UPF.EstablishAssociation(context.Background())
		t.Cleanup(node.UPF.CancelAssociation)
	}

	decision := ueQosModTestDecision()
	// PCF stub reachable with HTTP/2 over cleartext (prior knowledge), as the
	// openapi clients use for http URIs.
	pcf := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/sm-policies/smpolicy-259/update") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(decision); err != nil {
			t.Errorf("encode SmPolicyDecision: %v", err)
		}
	}))
	pcf.Config.Protocols = new(http.Protocols)
	pcf.Config.Protocols.SetUnencryptedHTTP2(true)
	pcf.Start()
	t.Cleanup(pcf.Close)

	sm := smf_context.NewSMContext("imsi-208930000000259", 5)
	t.Cleanup(func() { smf_context.RemoveSMContext(sm.Ref) })
	sm.Smf_PDUSess_SmContextCreateData = &models.Smf_PDUSess_SmContextCreateData{
		Supi: "imsi-208930000000259", PduSessionId: 5, Dnn: ueQosModTestDNN,
		SNssai: &models.Snssai{Sst: 1, Sd: "010203"},
	}
	sm.SelectedPDUSessionType = nasie.PDUSessType_IPv4
	sm.SessionRules[ueQosModTestRule] = &smf_context.SessionRule{
		DefQosQFI: 1,
		Pcf_SMPolCtrl_SessionRule: &models.Pcf_SMPolCtrl_SessionRule{
			SessRuleId:   ueQosModTestRule,
			AuthSessAmbr: &models.Ambr{Uplink: "1000 Kbps", Downlink: "1000 Kbps"},
			AuthDefQos:   &models.Pcf_SMPolCtrl_AuthorizedDefaultQos{Var5qi: 9, Arp: &models.Arp{PriorityLevel: 8}},
		},
	}
	sm.SelectedSessionRuleID = ueQosModTestRule
	sm.DnnConfiguration = models.Udm_SDM_DnnConfiguration{
		SessionAmbr: &models.Ambr{Uplink: "1 Gbps", Downlink: "1 Gbps"},
	}
	sm.SMPolicyID = "smpolicy-259"
	pcfAddr := pcf.Listener.Addr().(*net.TCPAddr)
	sm.SelectedPCFProfile = models.Nrf_NFDisc_NFProfile{NfServices: []models.Nrf_NFDisc_NFService{{
		ServiceName:     models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL,
		NfServiceStatus: models.Nrf_NFMgmt_NFServiceStatus_REGISTERED,
		Scheme:          models.UriScheme_HTTP,
		IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{{
			Ipv4Address: pcfAddr.IP.String(),
			Transport:   models.Nrf_NFMgmt_TransportProtocol_TCP,
			Port:        int32(pcfAddr.Port),
		}},
	}}}
	require.NoError(t, sm.AllocUeIP())
	require.NoError(t, sm.SelectDefaultDataPath())
	sm.Tunnel.UpdateANInformation(net.ParseIP("10.100.0.5").To4(), 0x42)
	sm.PFCPContext[ueQosModTestUPF].RemoteSEID = 0x259
	sm.SetState(smf_context.Active)

	// Install the default data path as PDU session establishment did.
	installed := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	p := newEventExposureProcessor(t)
	p.SetActivePFCPClient(installed)
	p.ActivateUPFSession(sm, nil)
	require.Len(t, installed.sent(), 1)

	p.SetActivePFCPClient(pfcpClient)
	return p, sm
}

func ueQosModTestDecision() models.Pcf_SMPolCtrl_SmPolicyDecision {
	return models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{"PccRuleId-2": {
			PccRuleId: "PccRuleId-2", Precedence: 100,
			RefQosData: []string{ueQosModTestQosID}, RefChgData: []string{ueQosModTestChgID},
			FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{
				{
					FlowDescription: "permit out 17 from 192.0.2.201/32 9999 to assigned",
					FlowDirection:   models.Pcf_SMPolCtrl_FlowDirectionRm_BIDIRECTIONAL,
				},
				{
					FlowDescription: "permit out 17 from 192.0.2.202/32 9999 to assigned",
					FlowDirection:   models.Pcf_SMPolCtrl_FlowDirectionRm_BIDIRECTIONAL,
				},
			},
		}},
		QosDecs: map[string]*models.Pcf_SMPolCtrl_QosData{ueQosModTestQosID: {
			QosId: ueQosModTestQosID, Var5qi: 9,
			Arp: &models.Arp{
				PriorityLevel: 8,
				PreemptCap:    models.PreemptionCapability_NOT_PREEMPT,
				PreemptVuln:   models.PreemptionVulnerability_NOT_PREEMPTABLE,
			},
		}},
		ChgDecs: map[string]*models.Pcf_SMPolCtrl_ChargingData{ueQosModTestChgID: {
			ChgId: ueQosModTestChgID, RatingGroup: 2, Offline: true,
		}},
	}
}

func ueQosModTestRequest() *message.PDUSessModReq {
	return &message.PDUSessModReq{
		PDUSessId: 5, PTI: 2,
		ReqQosRules: &nasie.QosRules{Rules: []nasie.QosRule{{
			OpCode: nasie.OpCode_CreateNewQosRule, Precedence: 100, QFI: 2,
			PktFilterList: []nasie.PacketFilter{{
				Dir: nasie.PFD_BiDir, Id: 1,
				Contents: nasie.PacketFilterContents{
					HavePIorNH: true, PIorNH: 17, RemoteAddr: "192.0.2.201/32", RemotePortRange: "9999",
				},
			}},
		}}},
		ReqQosFlowDescs: &nasie.QosFlowDescs{Descs: []nasie.QosFlowDesc{{QFI: 2, OpCode: 1, FiveQI: 9}}},
	}
}

// createdQFIs returns the QFIs of the Create QER IEs of a PFCP request.
func createdQFIs(t *testing.T, request *pfcpMessage.SessionModificationRequest) []uint8 {
	t.Helper()
	qfis := []uint8{}
	for _, qer := range request.CreateQER {
		qfi, err := qer.QFI()
		require.NoError(t, err)
		qfis = append(qfis, qfi)
	}
	return qfis
}

// updateSMContextWithUEModification sends the UE's PDU SESSION MODIFICATION
// REQUEST through Nsmf_PDUSession_UpdateSMContext, as the AMF forwards it.
// It returns the HTTP status, the N1 SM message and the QFIs the N2 PDU
// Session Resource Modify Request Transfer asks NG-RAN to add or modify.
func updateSMContextWithUEModification(
	t *testing.T, p *Processor, sm *smf_context.SMContext, rec *httptest.ResponseRecorder,
) (int, message.GSMMessage, []int64) {
	t.Helper()
	// The 5GSM payload of the OxiRusher scenario: PSI 5, PTI 2, a new QoS rule
	// (QFI 2, one UDP/9999 packet filter) and QoS flow description (QFI 2, 5QI 9).
	n1, err := hex.DecodeString("2e0502c97a000d05000a21c105301150270f02027900" +
		"1a0220450101090203010064030301006404030100640503010064")
	require.NoError(t, err)
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	p.HandlePDUSessionSMContextUpdate(c, models.UpdateSmContextRequestBody{
		JsonData:              &models.Smf_PDUSess_SmContextUpdateData{N1SmMsg: &models.RefToBinaryData{ContentId: "N1"}},
		BinaryDataN1SmMessage: &multipart.RelatedContent{ContentID: "N1", Content: n1},
	}, sm.Ref)

	var rsp models.UpdateSmContextResponse200
	require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
	require.NotNil(t, rsp.BinaryDataN1SmMessage)
	gsm, err := message.ParseGSM(rsp.BinaryDataN1SmMessage.Content)
	require.NoError(t, err)
	require.Equal(t, models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_REQ, rsp.JsonData.N2SmInfoType)
	require.NotNil(t, rsp.BinaryDataN2SmInformation)
	var transfer ngapie.PDUSessionResourceModifyRequestTransfer
	require.NoError(t, ngapie.UnmarshalBinary(rsp.BinaryDataN2SmInformation.Content, &transfer))
	qfis := []int64{}
	for _, item := range transfer.ProtocolIEs.List {
		if item.QosFlowAddOrModifyRequestList == nil {
			continue
		}
		for _, flow := range item.QosFlowAddOrModifyRequestList.List {
			qfis = append(qfis, flow.QosFlowIdentifier.Value)
		}
	}
	return rec.Code, gsm, qfis
}

// The QoS flow authorized for a UE-requested PDU session modification must be
// installed in the UPF (TS 23.502 4.3.3.2 step 2a): one N4 Session
// Modification creating the PDRs of both packet filters in each direction,
// their FARs, the QFI 2 QER and the flow-level charging URR.
func TestUERequestedQosFlowIsInstalledInUPF(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	p, sm := newUEQosModTestSession(t, client)

	rsp, err := p.HandlePDUSessionModificationRequest(sm, ueQosModTestRequest())
	require.NoError(t, err)
	require.NotNil(t, rsp.AuthoQosRules)

	requests := client.sent()
	require.Len(t, requests, 1, "no N4 Session Modification for the new QoS flow")
	request := requests[0]
	require.Len(t, request.CreatePDR, 4, "UL+DL PDR for each of the two packet filters")
	require.Len(t, request.CreateFAR, 2)
	require.Len(t, request.CreateURR, 1, "flow-level charging URR")
	require.Contains(t, createdQFIs(t, request), uint8(2))
	require.Empty(t, request.UpdatePDR)
	require.Empty(t, request.RemovePDR)
}

// Through Nsmf_PDUSession_UpdateSMContext: the N4 rules of QFI 2 reach the UPF
// before the response that carries the PDU Session Modification Command and
// the N2 PDU Session Resource Modify Request Transfer is written.
func TestUERequestedQosFlowInstalledBeforeModificationCommand(t *testing.T) {
	rec := httptest.NewRecorder()
	responseWrittenAtN4 := -1
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	client.onRequest = func() { responseWrittenAtN4 = rec.Body.Len() }
	p, sm := newUEQosModTestSession(t, client)

	status, gsm, n2QFIs := updateSMContextWithUEModification(t, p, sm, rec)
	require.Equal(t, http.StatusOK, status)
	cmd, ok := gsm.(*message.PDUSessModCmd)
	require.True(t, ok, "N1 SM message is %T, want a PDU Session Modification Command", gsm)
	require.NotNil(t, cmd.AuthoQosRules)
	require.Equal(t, []int64{2}, n2QFIs)

	requests := client.sent()
	require.Len(t, requests, 1, "no N4 Session Modification for the new QoS flow")
	require.Contains(t, createdQFIs(t, requests[0]), uint8(2))
	require.Zero(t, responseWrittenAtN4, "the N4 update must precede the N1/N2 response")
}

// A UPF refusal does not reject the UE's request, as on the PCF-initiated
// path: the PCF decision is already applied to the SM context, so the UE and
// NG-RAN get the QoS flow the SMF now holds. A Reject would leave the UE
// without a QoS rule the SMF keeps, and the next Command for that rule would
// modify a rule the UE does not have (TS 24.501 6.3.2.4 a) 8).
func TestUERequestedQosFlowUPFRefusalKeepsUEAndSMFInStep(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestRejected}
	p, sm := newUEQosModTestSession(t, client)

	status, gsm, n2QFIs := updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	require.Len(t, client.sent(), 1, "the N4 Session Modification was not attempted")
	require.Equal(t, http.StatusOK, status)
	cmd, ok := gsm.(*message.PDUSessModCmd)
	require.True(t, ok, "N1 SM message is %T, want a PDU Session Modification Command", gsm)
	require.NotNil(t, cmd.AuthoQosRules)
	require.Equal(t, []int64{2}, n2QFIs)
	require.Contains(t, sm.PCCRules, "PccRuleId-2")
	require.Contains(t, sm.AdditionalQosFlows, uint8(2))
}

// ueQosModUpdateSMContext sends one Nsmf_PDUSession_UpdateSMContext request
// without N1 SM information, as the AMF does for UP connection changes.
func ueQosModUpdateSMContext(
	t *testing.T, p *Processor, sm *smf_context.SMContext, body models.UpdateSmContextRequestBody,
) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	p.HandlePDUSessionSMContextUpdate(c, body, sm.Ref)
	return rec
}

// ueQosModAccessFAR returns the ID and IE of the one Create or Update FAR that
// forwards towards the access side (the AN tunnel).
func ueQosModAccessFAR(t *testing.T, fars []*ie.IE) (uint32, *ie.IE) {
	t.Helper()
	var found []*ie.IE
	for _, far := range fars {
		children, err := far.ValueAsGrouped()
		require.NoError(t, err)
		for _, child := range children {
			if child.Type != ie.ForwardingParameters && child.Type != ie.UpdateForwardingParameters {
				continue
			}
			if iface, ifaceErr := child.DestinationInterface(); ifaceErr == nil && iface == ie.DstInterfaceAccess {
				found = append(found, far)
			}
		}
	}
	require.Len(t, found, 1, "want exactly one FAR towards the access side")
	farID, err := found[0].FARID()
	require.NoError(t, err)
	return farID, found[0]
}

// While the user plane is deactivated, the downlink FAR of the new QoS flow is
// created to buffer and notify, like the session's existing DL FARs (TS 23.501
// 5.8.3.2), not to forward to the released AN tunnel. The activation that
// follows the Service Request forwards it to the new AN tunnel.
func TestUERequestedQosFlowBuffersWhileUserPlaneDeactivated(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	p, sm := newUEQosModTestSession(t, client)

	// UE to CM-IDLE: the AMF deactivates the user plane, the existing DL FAR
	// is set to buffer/notify.
	rec := ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{UpCnxState: models.Smf_PDUSess_UpCnxState_DEACTIVATED},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, client.sent(), 1)
	_, deactivated := ueQosModAccessFAR(t, client.sent()[0].UpdateFAR)
	require.True(t, deactivated.HasBUFF())

	status, _, n2QFIs := updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, []int64{2}, n2QFIs)
	requests := client.sent()
	require.Len(t, requests, 2, "no N4 Session Modification for the new QoS flow")
	require.Contains(t, createdQFIs(t, requests[1]), uint8(2))
	newDLFARID, created := ueQosModAccessFAR(t, requests[1].CreateFAR)
	require.True(t, created.HasBUFF(), "new DL FAR must buffer while the user plane is deactivated")
	require.True(t, created.HasNOCP(), "new DL FAR must notify the SMF of the first buffered packet")
	require.False(t, created.HasFORW(), "new DL FAR forwards to the released AN tunnel")
	createdChildren, err := created.CreateFAR()
	require.NoError(t, err)
	for _, child := range createdChildren {
		if child.Type == ie.ApplyAction {
			require.NoError(t, child.ValidateApplyAction(), "TS 29.244 8.2.26 flag combination")
		}
	}

	// Service Request: the user plane is activated on a new AN tunnel.
	rec = ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{UpCnxState: models.Smf_PDUSess_UpCnxState_ACTIVATING},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	transfer, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceSetupResponseTransfer{
		DLQosFlowPerTNLInformation: &ngapie.QosFlowPerTNLInformation{
			UPTransportLayerInformation: &ngapie.UPTransportLayerInformation{Choice: &ngapie.GTPTunnel{
				TransportLayerAddress: &ngapie.TransportLayerAddress{
					Value: aper.BitString{Bytes: net.ParseIP("10.100.0.6").To4(), BitLength: 32},
				},
				GTPTEID: &ngapie.GTPTEID{Value: []byte{0, 0, 0, 0x43}},
			}},
			AssociatedQosFlowList: &ngapie.AssociatedQosFlowList{List: []ngapie.AssociatedQosFlowItem{
				{QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 1}},
				{QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 2}},
			}},
		},
	})
	require.NoError(t, err)
	rec = ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_SETUP_RSP,
			N2SmInfo:     &models.RefToBinaryData{ContentId: "N2"},
		},
		BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "N2", Content: transfer},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	requests = client.sent()
	require.Len(t, requests, 3)
	var activated *ie.IE
	for _, far := range requests[2].UpdateFAR {
		if id, idErr := far.FARID(); idErr == nil && id == newDLFARID {
			activated = far
		}
	}
	require.NotNil(t, activated, "activation does not update the new DL FAR")
	require.True(t, activated.HasFORW())
	require.False(t, activated.HasBUFF())
	params, err := activated.ValueAsGrouped()
	require.NoError(t, err)
	var header *ie.OuterHeaderCreationFields
	for _, child := range params {
		if child.Type == ie.UpdateForwardingParameters {
			header, err = child.OuterHeaderCreation()
			require.NoError(t, err)
		}
	}
	require.NotNil(t, header)
	require.Equal(t, uint32(0x43), header.TEID)
	require.Equal(t, net.ParseIP("10.100.0.6").To4(), header.IPv4Address.To4())
}

func TestPCFInitiatedAllocationReport(t *testing.T) {
	const id = "PccRuleId-2"
	for _, tc := range []struct {
		name          string
		pfcpCause     uint8
		ranAccepts    bool
		updateSession bool
		appOnly       bool
	}{
		{name: "AppID-only dedicated flow", pfcpCause: ie.CauseRequestAccepted, ranAccepts: true, appOnly: true},
		{name: "RAN accepts the new QFI", pfcpCause: ie.CauseRequestAccepted, ranAccepts: true},
		{
			name: "PCF updates the session after success", pfcpCause: ie.CauseRequestAccepted,
			ranAccepts: true, updateSession: true,
		},
		{name: "RAN rejects the new QFI", pfcpCause: ie.CauseRequestAccepted},
		{name: "UPF rejects the allocation", pfcpCause: ie.CauseRequestRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &ueQosModPFCPClient{cause: tc.pfcpCause}
			p, sm := newUEQosModTestSession(t, client)
			sm.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATED

			updatedSession := *sm.SessionRules[ueQosModTestRule].Pcf_SMPolCtrl_SessionRule
			updatedSession.AuthSessAmbr = &models.Ambr{Uplink: "7000 Kbps", Downlink: "8000 Kbps"}
			reports := make(chan models.Pcf_SMPolCtrl_SmPolicyUpdateContextData, 2)
			pcf := newQoSAllocationTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.True(t, strings.HasSuffix(r.URL.Path, "/sm-policies/"+sm.SMPolicyID+"/update"))
				var report models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&report))
				reports <- report
				if tc.updateSession {
					w.Header().Set("Content-Type", "application/json")
					assert.NoError(t, json.NewEncoder(w).Encode(models.Pcf_SMPolCtrl_SmPolicyDecision{
						SessRules: map[string]*models.Pcf_SMPolCtrl_SessionRule{ueQosModTestRule: &updatedSession},
					}))
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			addr := pcf.Listener.Addr().(*net.TCPAddr)
			sm.SelectedPCFProfile.NfServices[0].IpEndPoints[0].Ipv4Address = addr.IP.String()
			sm.SelectedPCFProfile.NfServices[0].IpEndPoints[0].Port = int32(addr.Port)

			transfers := make(chan models.N1N2MessageTransferRequestBody, 2)
			amf := newQoSAllocationTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.True(t, strings.HasSuffix(r.URL.Path, "/n1-n2-messages"))
				assert.NotEmpty(t, client.sent(), "UPF must be updated before N1/N2 transfer")
				var transfer models.N1N2MessageTransferRequestBody
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) ||
					!assert.NoError(t, openapi.Deserialize(&transfer, body, r.Header.Get("Content-Type"))) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				transfers <- transfer
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(models.Amf_Comm_N1N2MessageTransferRspData{
					Cause: models.Amf_Comm_N1N2MessageTransferCause_N1_N2_TRANSFER_INITIATED,
				}))
			})
			sm.CommunicationClientApiPrefix = amf.URL

			decision := ueQosModTestDecision()
			if tc.appOnly {
				old := factory.UERoutingConfig
				t.Cleanup(func() { factory.UERoutingConfig = old })
				factory.UERoutingConfig = &factory.RoutingConfig{PfdDatas: []*factory.PfdDataForApp{{
					AppID: "edge", Pfds: []factory.PfdContent{{
						FlowDescriptions: []string{decision.PccRules[id].FlowInfos[0].FlowDescription},
					}},
				}}}
				decision.PccRules[id].FlowInfos = nil
				decision.PccRules[id].AppId = "edge"
			}
			qos := decision.QosDecs[ueQosModTestQosID]
			qos.Var5qi = 2
			qos.GbrUl, qos.GbrDl = "1000 Kbps", ueQosModTestRate2M
			qos.MaxbrUl, qos.MaxbrDl = ueQosModTestRate3M, ueQosModTestRate4M
			decision.PolicyCtrlReqTriggers = []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
				models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SUCC_RES_ALLO,
			}
			decision.LastReqRuleData = []models.Pcf_SMPolCtrl_RequestedRuleData{{
				RefPccRuleIds: []string{id},
				ReqData: []models.Pcf_SMPolCtrl_RequestedRuleDataType{
					models.Pcf_SMPolCtrl_RequestedRuleDataType_SUCC_RES_ALLO,
				},
			}}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{SmPolicyDecision: &decision}, sm.Ref)
			c.Writer.WriteHeaderNow()
			if tc.pfcpCause == ie.CauseRequestAccepted {
				require.Equal(t, http.StatusNoContent, recorder.Code)
			} else {
				require.Equal(t, http.StatusInternalServerError, recorder.Code)
			}

			if tc.pfcpCause == ie.CauseRequestAccepted {
				require.Empty(t, reports, "AMF acknowledgement is not a resource allocation outcome")
				var transfer models.N1N2MessageTransferRequestBody
				select {
				case transfer = <-transfers:
				default:
					t.Fatal("SMF did not send an N1/N2 modification")
				}
				info := transfer.JsonData.N2InfoContainer.SmInfo.N2InfoContent
				require.Equal(t, models.Amf_Comm_NgapIeType_PDU_RES_MOD_REQ, info.NgapIeType)
				gsm, err := message.ParseGSM(relatedBytes(transfer.BinaryDataN1Message))
				require.NoError(t, err)
				command, ok := gsm.(*message.PDUSessModCmd)
				require.True(t, ok, "expected a NAS PDU Session Modification Command")
				require.Zero(t, command.PTI)
				qfi := sm.PCCRules[id].QFI
				if tc.appOnly {
					require.Nil(t, command.AuthoQosRules)
				} else {
					require.Len(t, command.AuthoQosRules.Rules, 1)
					require.Equal(t, qfi, command.AuthoQosRules.Rules[0].QFI)
				}
				require.Len(t, command.AuthoQosFlowDescs.Descs, 1)
				require.Equal(t, qfi, command.AuthoQosFlowDescs.Descs[0].QFI)
				require.Equal(t, uint8(2), command.AuthoQosFlowDescs.Descs[0].FiveQI)

				transferRsp := ngapie.PDUSessionResourceModifyResponseTransfer{}
				qfiID := &ngapie.QosFlowIdentifier{Value: int64(qfi)}
				if tc.ranAccepts {
					transferRsp.QosFlowAddOrModifyResponseList = &ngapie.QosFlowAddOrModifyResponseList{
						List: []ngapie.QosFlowAddOrModifyResponseItem{{QosFlowIdentifier: qfiID}},
					}
				} else {
					transferRsp.QosFlowFailedToAddOrModifyList = &ngapie.QosFlowListWithCause{
						List: []ngapie.QosFlowWithCauseItem{{
							QosFlowIdentifier: qfiID,
							Cause: &ngapie.Cause{Choice: &ngapie.CauseRadioNetwork{
								Value: ngapie.CauseRadioNetworkPresentUnspecified,
							}},
						}},
					}
				}
				receiveN2 := func(response *ngapie.PDUSessionResourceModifyResponseTransfer) {
					t.Helper()
					body, encodeErr := ngapie.MarshalBinary(response)
					require.NoError(t, encodeErr)
					ranRecorder := httptest.NewRecorder()
					ran, _ := gin.CreateTestContext(ranRecorder)
					p.HandlePDUSessionSMContextUpdate(ran, models.UpdateSmContextRequestBody{
						JsonData: &models.Smf_PDUSess_SmContextUpdateData{
							N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP,
						},
						BinaryDataN2SmInformation: related("PDU_RES_MOD_RSP", body),
					}, sm.Ref)
					require.Equal(t, http.StatusOK, ranRecorder.Code)
				}
				receiveN2(&ngapie.PDUSessionResourceModifyResponseTransfer{})
				require.Empty(t, reports, "a response without the requested QFI must not report success")
				receiveN2(&transferRsp)
				if tc.ranAccepts {
					require.NotNil(t, sm.PendingPolicyAllocation, "RAN acceptance must still wait for the UE")
					receivePolicyAllocationN1(t, p, sm, false, 0)
				}
			} else {
				require.Empty(t, transfers)
			}

			require.Nil(t, sm.PendingPolicyAllocation)
			if !tc.ranAccepts {
				require.NotContains(t, sm.PCCRules, id)
				if tc.pfcpCause != ie.CauseRequestAccepted {
					select {
					case report := <-reports:
						require.Empty(t, report.RepPolicyCtrlReqTriggers)
						require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
							PccRuleIds: []string{id}, RuleStatus: models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
							FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
						}}, report.RuleReports)
					case <-time.After(time.Second):
						t.Fatal("UPF rejection was not reported to PCF")
					}
				}
				requireNoSuccessfulAllocation(t, reports)
				return
			}
			select {
			case report := <-reports:
				require.Equal(t, decision.PolicyCtrlReqTriggers, report.RepPolicyCtrlReqTriggers)
				require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
					PccRuleIds: []string{id},
					RuleStatus: models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
				}}, report.RuleReports)
			case <-time.After(time.Second):
				t.Fatal("PCF did not receive a successful allocation report")
			}
			if tc.appOnly {
				require.NotContains(t, sm.PCCRuleIDToQoSRuleID, id)
			} else {
				require.NotZero(t, sm.PCCRuleIDToQoSRuleID[id])
			}
			if tc.updateSession {
				require.Eventually(t, func() bool {
					sm.SMLock.Lock()
					defer sm.SMLock.Unlock()
					return sm.SelectedSessionRule().AuthSessAmbr.Uplink == "7000 Kbps" &&
						sm.SelectedSessionRule().AuthSessAmbr.Downlink == "8000 Kbps"
				}, time.Second, time.Millisecond, "PCF policy response after allocation was discarded")
			}
		})
	}
}

func requireNoSuccessfulAllocation(t *testing.T, reports <-chan models.Pcf_SMPolCtrl_SmPolicyUpdateContextData) {
	t.Helper()
	timeout := time.NewTimer(50 * time.Millisecond)
	defer timeout.Stop()
	failures := 0
	for {
		select {
		case report := <-reports:
			require.Empty(t, report.RepPolicyCtrlReqTriggers)
			require.NotEmpty(t, report.RuleReports)
			for _, rule := range report.RuleReports {
				require.NotEmpty(t, rule.FailureCode)
			}
			// A companion failure reporter can deliver the rejection once.
			failures++
			require.LessOrEqual(t, failures, 1)
		case <-timeout.C:
			return
		}
	}
}

func newQoSAllocationTestServer(t *testing.T, fn http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(fn)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func receivePolicyAllocationN1(t *testing.T, p *Processor, sm *smf_context.SMContext, reject bool, pti uint8) {
	t.Helper()
	var command message.GSMMessage = &message.PDUSessModComplete{PDUSessId: uint8(sm.PDUSessionID), PTI: pti}
	if reject {
		command = &message.PDUSessModCmdRej{
			PDUSessId: uint8(sm.PDUSessionID), PTI: pti, Cause5GSM: &nasie.Cause5GSM{Value: 0x53},
		}
	}
	nas, err := command.MarshalBinary()
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	p.HandlePDUSessionSMContextUpdate(c, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{}, BinaryDataN1SmMessage: related("GSM_NAS", nas),
	}, sm.Ref)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func receivePolicyAllocationN2(t *testing.T, p *Processor, sm *smf_context.SMContext) {
	t.Helper()
	transfer := &ngapie.PDUSessionResourceModifyResponseTransfer{
		QosFlowAddOrModifyResponseList: &ngapie.QosFlowAddOrModifyResponseList{
			List: []ngapie.QosFlowAddOrModifyResponseItem{{QosFlowIdentifier: &ngapie.QosFlowIdentifier{
				Value: int64(sm.PCCRules["PccRuleId-2"].QFI),
			}}},
		},
	}
	encoded, err := ngapie.MarshalBinary(transfer)
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	p.HandlePDUSessionSMContextUpdate(c, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP,
		},
		BinaryDataN2SmInformation: related("PDU_RES_MOD_RSP", encoded),
	}, sm.Ref)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func startPolicyAllocationTimerTest(t *testing.T, expiry time.Duration) (
	*Processor, *smf_context.SMContext, <-chan models.N1N2MessageTransferRequestBody,
	<-chan models.Pcf_SMPolCtrl_SmPolicyUpdateContextData,
) {
	t.Helper()
	p, sm := newUEQosModTestSession(t, &ueQosModPFCPClient{cause: ie.CauseRequestAccepted})
	sm.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATED
	factory.SmfConfig.Configuration.T3591 = &factory.TimerValue{Enable: true, ExpireTime: expiry, MaxRetryTimes: 1}
	reports := make(chan models.Pcf_SMPolCtrl_SmPolicyUpdateContextData, 8)
	pcf := newQoSAllocationTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var report models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&report))
		reports <- report
		w.WriteHeader(http.StatusNoContent)
	})
	addr := pcf.Listener.Addr().(*net.TCPAddr)
	sm.SelectedPCFProfile.NfServices[0].IpEndPoints[0].Ipv4Address = addr.IP.String()
	sm.SelectedPCFProfile.NfServices[0].IpEndPoints[0].Port = int32(addr.Port)
	transfers := make(chan models.N1N2MessageTransferRequestBody, 8)
	amf := newQoSAllocationTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var transfer models.N1N2MessageTransferRequestBody
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) ||
			!assert.NoError(t, openapi.Deserialize(&transfer, body, r.Header.Get("Content-Type"))) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		transfers <- transfer
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(models.Amf_Comm_N1N2MessageTransferRspData{
			Cause: models.Amf_Comm_N1N2MessageTransferCause_N1_N2_TRANSFER_INITIATED,
		}))
	})
	sm.CommunicationClientApiPrefix = amf.URL
	decision := ueQosModTestDecision()
	decision.QosDecs[ueQosModTestQosID].Var5qi = 2
	decision.LastReqRuleData = []models.Pcf_SMPolCtrl_RequestedRuleData{{
		RefPccRuleIds: []string{"PccRuleId-2"},
		ReqData: []models.Pcf_SMPolCtrl_RequestedRuleDataType{
			models.Pcf_SMPolCtrl_RequestedRuleDataType_SUCC_RES_ALLO,
		},
	}}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{SmPolicyDecision: &decision}, sm.Ref)
	require.Equal(t, http.StatusNoContent, c.Writer.Status())
	t.Cleanup(func() {
		sm.SMLock.Lock()
		defer sm.SMLock.Unlock()
		if allocation := sm.PendingPolicyAllocation; allocation != nil {
			allocation.Timer.Stop()
			sm.StopT3591()
			sm.PendingPolicyAllocation = nil
			close(allocation.Done)
		}
	})
	return p, sm, transfers, reports
}

func TestPolicyAllocationT3591(t *testing.T) {
	p, sm, transfers, reports := startPolicyAllocationTimerTest(t, 60*time.Millisecond)
	initial := <-transfers
	sm.SMLock.Lock()
	allocation, timer := sm.PendingPolicyAllocation, sm.T3591
	sm.SMLock.Unlock()
	receivePolicyAllocationN2(t, p, sm)
	for count := 0; count < 4; count++ {
		select {
		case retry := <-transfers:
			require.Equal(t, relatedBytes(initial.BinaryDataN1Message), relatedBytes(retry.BinaryDataN1Message))
			require.Nil(t, retry.JsonData.N2InfoContainer, "T3591 retransmits N1 only")
			require.Nil(t, retry.BinaryDataN2Information)
			if count == 0 {
				sm.SMLock.Lock()
				pending := sm.PendingPolicyAllocation
				sm.SMLock.Unlock()
				require.Same(t, allocation, pending, "first NAS expiry must not abort")
			}
		case <-time.After(time.Second):
			t.Fatal("missing T3591 retransmission")
		}
	}
	select {
	case <-allocation.Done:
	case <-time.After(time.Second):
		t.Fatal("fifth T3591 expiry did not finish the procedure")
	}
	require.EqualValues(t, 5, timer.ExpireTimes())
	sm.SMLock.Lock()
	pending, nasTimer, state := sm.PendingPolicyAllocation, sm.T3591, sm.State()
	_, installed := sm.PCCRules["PccRuleId-2"]
	sm.SMLock.Unlock()
	require.Nil(t, pending)
	require.Nil(t, nasTimer)
	require.False(t, installed)
	require.Equal(t, smf_context.Active, state)
	select {
	case report := <-reports:
		require.Empty(t, report.RepPolicyCtrlReqTriggers)
		require.Equal(t, models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL, report.RuleReports[0].FailureCode)
	case <-time.After(time.Second):
		t.Fatal("NAS timeout was not reported to PCF")
	}
}

func TestPolicyAllocationN1AndN2AreIndependent(t *testing.T) {
	const ranTimeout = "RAN timeout"
	for _, mode := range []string{"UE first", "RAN first", ranTimeout, "UE rejects"} {
		t.Run(mode, func(t *testing.T) {
			p, sm, transfers, reports := startPolicyAllocationTimerTest(t, time.Hour)
			<-transfers
			allocation := sm.PendingPolicyAllocation
			if mode == "UE first" || mode == ranTimeout {
				receivePolicyAllocationN1(t, p, sm, false, 0)
				require.Nil(t, sm.T3591)
			} else {
				receivePolicyAllocationN2(t, p, sm)
				require.NotNil(t, sm.T3591, "RAN response must not stop T3591")
			}
			require.Same(t, allocation, sm.PendingPolicyAllocation)
			require.Empty(t, reports)
			switch mode {
			case ranTimeout:
				sm.SMLock.Lock()
				allocation.Timer.Reset(time.Millisecond)
				sm.SMLock.Unlock()
				select {
				case <-allocation.Done:
				case <-time.After(time.Second):
					t.Fatal("RAN deadline did not finish the procedure")
				}
			case "UE first":
				receivePolicyAllocationN2(t, p, sm)
			default:
				receivePolicyAllocationN1(t, p, sm, false, 7)
				require.Same(t, allocation, sm.PendingPolicyAllocation, "unrelated PTI must not complete the procedure")
				receivePolicyAllocationN1(t, p, sm, mode == "UE rejects", 0)
			}
			select {
			case report := <-reports:
				if mode == "UE rejects" || mode == ranTimeout {
					require.Empty(t, report.RepPolicyCtrlReqTriggers)
					require.Equal(t, models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL, report.RuleReports[0].FailureCode)
				} else {
					require.Equal(t, []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
						models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SUCC_RES_ALLO,
					}, report.RepPolicyCtrlReqTriggers)
				}
			case <-time.After(time.Second):
				t.Fatal("PCF did not receive allocation outcome")
			}
		})
	}
}

// A successful allocation report can itself return another resource request.
// Exercise real HTTP/multipart boundaries and N4 messages, not only local policy.
func TestPolicyAllocationResponseUpdatesQoS(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		explicitPCC, ueFirst, rejectUE, unchanged bool
	}{
		{name: "QoS data only; RAN first"},
		{name: "PCC and QoS data; UE first", explicitPCC: true, ueFirst: true},
		{name: "UE rejects returned QoS", rejectUE: true},
		{name: "unchanged resources need no new N1 N2", unchanged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "PccRuleId-2"
			client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
			p, sm := newUEQosModTestSession(t, client)
			sm.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATED
			t.Cleanup(func() {
				sm.SMLock.Lock()
				defer sm.SMLock.Unlock()
				if pending := sm.PendingPolicyAllocation; pending != nil {
					if pending.Timer != nil {
						pending.Timer.Stop()
					}
					sm.StopT3591()
					sm.PendingPolicyAllocation = nil
					close(pending.Done)
				}
			})
			initial := ueQosModTestDecision()
			qos := initial.QosDecs[ueQosModTestQosID]
			qos.Var5qi = 2
			qos.GbrUl, qos.GbrDl = "1000 Kbps", ueQosModTestRate2M
			qos.MaxbrUl, qos.MaxbrDl = ueQosModTestRate3M, ueQosModTestRate4M
			initial.LastReqRuleData = []models.Pcf_SMPolCtrl_RequestedRuleData{{
				RefPccRuleIds: []string{id},
				ReqData: []models.Pcf_SMPolCtrl_RequestedRuleDataType{
					models.Pcf_SMPolCtrl_RequestedRuleDataType_SUCC_RES_ALLO,
				},
			}}
			changed := *qos
			if !tc.unchanged {
				changed.GbrUl, changed.GbrDl = ueQosModTestRate2M, ueQosModTestRate3M
			}
			returned := models.Pcf_SMPolCtrl_SmPolicyDecision{
				QosDecs:         map[string]*models.Pcf_SMPolCtrl_QosData{ueQosModTestQosID: &changed},
				LastReqRuleData: initial.LastReqRuleData,
			}
			if tc.explicitPCC {
				returned.PccRules = initial.PccRules
			}
			reports := make(chan models.Pcf_SMPolCtrl_SmPolicyUpdateContextData, 4)
			var reportCount atomic.Int32
			pcf := newQoSAllocationTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				var report models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&report))
				reports <- report
				if reportCount.Add(1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					assert.NoError(t, json.NewEncoder(w).Encode(returned))
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
			})
			addr := pcf.Listener.Addr().(*net.TCPAddr)
			sm.SelectedPCFProfile.NfServices[0].IpEndPoints[0].Ipv4Address = addr.IP.String()
			sm.SelectedPCFProfile.NfServices[0].IpEndPoints[0].Port = int32(addr.Port)
			transfers := make(chan models.N1N2MessageTransferRequestBody, 4)
			amf := newQoSAllocationTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				var transfer models.N1N2MessageTransferRequestBody
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) ||
					!assert.NoError(t, openapi.Deserialize(&transfer, body, r.Header.Get("Content-Type"))) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				transfers <- transfer
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(models.Amf_Comm_N1N2MessageTransferRspData{
					Cause: models.Amf_Comm_N1N2MessageTransferCause_N1_N2_TRANSFER_INITIATED,
				}))
			})
			sm.CommunicationClientApiPrefix = amf.URL
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/update", nil)
			p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{SmPolicyDecision: &initial}, sm.Ref)
			require.Equal(t, http.StatusNoContent, c.Writer.Status())
			select {
			case <-transfers:
			case <-time.After(time.Second):
				t.Fatal("initial N1/N2 modification missing")
			}
			receivePolicyAllocationN2(t, p, sm)
			receivePolicyAllocationN1(t, p, sm, false, 0)
			select {
			case report := <-reports:
				require.Equal(t, []string{id}, report.RuleReports[0].PccRuleIds)
				require.Equal(t, []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
					models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SUCC_RES_ALLO,
				}, report.RepPolicyCtrlReqTriggers)
			case <-time.After(time.Second):
				t.Fatal("first allocation report missing")
			}
			if tc.unchanged {
				select {
				case report := <-reports:
					require.Equal(t, models.Pcf_SMPolCtrl_RuleStatus_ACTIVE, report.RuleReports[0].RuleStatus)
				case <-time.After(time.Second):
					t.Fatal("existing confirmed resources were not reported")
				}
				require.Empty(t, transfers, "unchanged resources must not reconfigure the RAN")
				return
			}
			var transfer models.N1N2MessageTransferRequestBody
			select {
			case transfer = <-transfers:
			case <-time.After(time.Second):
				t.Fatal("PCF returned new GBR but SMF did not send a second N1/N2 modification")
			}
			require.Empty(t, reports, "second AMF acknowledgement is not a resource outcome")
			gsm, err := message.ParseGSM(relatedBytes(transfer.BinaryDataN1Message))
			require.NoError(t, err)
			command, ok := gsm.(*message.PDUSessModCmd)
			require.True(t, ok)
			require.Len(t, command.AuthoQosFlowDescs.Descs, 1)
			nasUL, err := smfutil.BitRateTokbps(command.AuthoQosFlowDescs.Descs[0].GFBRUplink)
			require.NoError(t, err)
			nasDL, err := smfutil.BitRateTokbps(command.AuthoQosFlowDescs.Descs[0].GFBRDownlink)
			require.NoError(t, err)
			require.EqualValues(t, 2000, nasUL)
			require.EqualValues(t, 3000, nasDL)
			n2 := &ngapie.PDUSessionResourceModifyRequestTransfer{}
			require.NoError(t, ngapie.UnmarshalBinary(relatedBytes(transfer.BinaryDataN2Information), n2))
			found := false
			for _, info := range n2.ProtocolIEs.List {
				if info.QosFlowAddOrModifyRequestList == nil {
					continue
				}
				require.Len(t, info.QosFlowAddOrModifyRequestList.List, 1)
				gbr := info.QosFlowAddOrModifyRequestList.List[0].QosFlowLevelQosParameters.GBRQosInformation
				require.NotNil(t, gbr)
				require.EqualValues(t, 2000000, gbr.GuaranteedFlowBitRateUL.Value)
				require.EqualValues(t, 3000000, gbr.GuaranteedFlowBitRateDL.Value)
				found = true
			}
			require.True(t, found, "new GBR must reach the RAN")
			found = false
			for _, request := range client.sent() {
				for _, qer := range append(append([]*ie.IE{}, request.CreateQER...), request.UpdateQER...) {
					ul, ulErr := qer.GBRUL()
					dl, dlErr := qer.GBRDL()
					if ulErr == nil && dlErr == nil && ul == 2000 && dl == 3000 {
						found = true
					}
				}
			}
			require.True(t, found, "new GBR must also reach the UPF")
			if tc.rejectUE {
				receivePolicyAllocationN1(t, p, sm, true, 0)
			} else {
				if tc.ueFirst {
					receivePolicyAllocationN1(t, p, sm, false, 0)
				} else {
					receivePolicyAllocationN2(t, p, sm)
				}
				requireNoSuccessfulAllocation(t, reports)
				if tc.ueFirst {
					receivePolicyAllocationN2(t, p, sm)
				} else {
					receivePolicyAllocationN1(t, p, sm, false, 0)
				}
			}
			select {
			case report := <-reports:
				require.Equal(t, []string{id}, report.RuleReports[0].PccRuleIds)
				if tc.rejectUE {
					require.Empty(t, report.RepPolicyCtrlReqTriggers)
					require.Equal(t, models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL, report.RuleReports[0].FailureCode)
					sm.SMLock.Lock()
					require.Equal(t, "1000 Kbps", sm.QosDatas[ueQosModTestQosID].GbrUl)
					sm.SMLock.Unlock()
				} else {
					require.Equal(t, models.Pcf_SMPolCtrl_RuleStatus_ACTIVE, report.RuleReports[0].RuleStatus)
					require.Equal(t, []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
						models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SUCC_RES_ALLO,
					}, report.RepPolicyCtrlReqTriggers)
				}
			case <-time.After(time.Second):
				t.Fatal("second allocation outcome was not reported")
			}
			sm.SMLock.Lock()
			require.Nil(t, sm.PendingPolicyAllocation)
			require.Equal(t, smf_context.Active, sm.State())
			sm.SMLock.Unlock()
		})
	}
}

func TestReturnedPolicyWaitsForPendingAllocation(t *testing.T) {
	p, sm, transfers, reports := startPolicyAllocationTimerTest(t, time.Second)
	<-transfers
	decision := ueQosModTestDecision()
	decision.QosDecs[ueQosModTestQosID].Var5qi = 2
	decision.QosDecs[ueQosModTestQosID].GbrUl = "1500 Kbps"
	decision.QosDecs[ueQosModTestQosID].GbrDl = "2500 Kbps"
	decision.QosDecs[ueQosModTestQosID].MaxbrUl = ueQosModTestRate3M
	decision.QosDecs[ueQosModTestQosID].MaxbrDl = ueQosModTestRate4M
	decision.LastReqRuleData = []models.Pcf_SMPolCtrl_RequestedRuleData{{
		RefPccRuleIds: []string{"PccRuleId-2"},
		ReqData: []models.Pcf_SMPolCtrl_RequestedRuleDataType{
			models.Pcf_SMPolCtrl_RequestedRuleDataType_SUCC_RES_ALLO,
		},
	}}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		p.enforceSmPolicyUpdateResponse(sm.Ref, &decision)
	}()
	select {
	case <-finished:
		t.Fatal("returned policy overwrote an outstanding allocation")
	case <-time.After(50 * time.Millisecond):
	}
	require.Empty(t, transfers)
	receivePolicyAllocationN2(t, p, sm)
	receivePolicyAllocationN1(t, p, sm, false, 0)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("returned policy did not resume after the outstanding allocation")
	}
	select {
	case <-transfers:
	case <-time.After(time.Second):
		t.Fatal("returned policy did not start its own N1/N2 modification")
	}
	receivePolicyAllocationN1(t, p, sm, false, 0)
	receivePolicyAllocationN2(t, p, sm)
	for range 2 {
		select {
		case report := <-reports:
			require.Equal(t, models.Pcf_SMPolCtrl_RuleStatus_ACTIVE, report.RuleReports[0].RuleStatus)
		case <-time.After(time.Second):
			t.Fatal("each confirmed allocation must have its own report")
		}
	}
}

func TestAppIDOnlyQoSRuleModification(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	old := factory.UERoutingConfig
	t.Cleanup(func() { factory.UERoutingConfig = old })
	factory.UERoutingConfig = &factory.RoutingConfig{PfdDatas: []*factory.PfdDataForApp{{
		AppID: "edge", Pfds: []factory.PfdContent{{FlowDescriptions: []string{"permit out 6 from 192.0.2.1 443 to any"}}},
	}}}

	const app = `{"pccRules":{"app":{"pccRuleId":"app","appId":"edge","precedence":10,"refQosData":["QosId-2"]}}}`
	const explicit = `{"pccRules":{"app":{"pccRuleId":"app","precedence":10,"refQosData":["QosId-2"],
		"flowInfos":[{"flowDescription":"permit out 6 from 192.0.2.1/32 443 to assigned","flowDirection":"BIDIRECTIONAL"}]}}}`
	modify := func(decision string) *nasie.QosRules {
		t.Helper()
		pcf.answer(decision)
		req := ueQosModTestRequest()
		req.PDUSessId = uint8(sm.PDUSessionID)
		cmd, err := p.HandlePDUSessionModificationRequest(sm, req)
		require.NoError(t, err)
		wire, err := cmd.MarshalBinary()
		require.NoError(t, err)
		decoded, err := message.ParseGSM(wire)
		require.NoError(t, err)
		return decoded.(*message.PDUSessModCmd).AuthoQosRules
	}

	require.Nil(t, modify(app))
	require.Contains(t, sm.PCCRules, "app")
	require.NotContains(t, sm.PCCRuleIDToQoSRuleID, "app")
	require.Nil(t, modify(app))
	created := modify(explicit)
	require.NotNil(t, created)
	require.Len(t, created.Rules, 1)
	require.Equal(t, nasie.OpCode_CreateNewQosRule, created.Rules[0].OpCode)
	require.NotEmpty(t, created.Rules[0].PktFilterList)
	deleted := modify(app)
	require.NotNil(t, deleted)
	require.Len(t, deleted.Rules, 1)
	require.Equal(t, nasie.OpCode_DelExistingQosRule, deleted.Rules[0].OpCode)
	require.Equal(t, created.Rules[0].RuleId, deleted.Rules[0].RuleId)
	require.NotContains(t, sm.PCCRuleIDToQoSRuleID, "app")
	require.Nil(t, modify(`{"pccRules":{"app":null}}`))
	require.NotContains(t, sm.PCCRules, "app")
}
