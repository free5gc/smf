package processor

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"

	nasie "github.com/free5gc/nas/ie"
	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/factory"
)

const (
	ruleReportTestUPF      = "192.0.2.71"
	ruleReportTestDNN      = "internet"
	ruleReportTestPolicyID = "smpolicy-1241"
	ruleReportTestPccRule  = "PccRuleId-2"
	ruleReportTestQosID    = "QosId-2"
)

// ruleReportPCF is a PCF stub recording the SM policy updates it receives.
type ruleReportPCF struct {
	mu      sync.Mutex
	updates []models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
	// SM policy decision answered to the updates; an empty decision if not set
	decision string
}

// answer sets the SM policy decision answered to the next SM policy updates.
func (f *ruleReportPCF) answer(decision string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decision = decision
}

func (f *ruleReportPCF) received() []models.Pcf_SMPolCtrl_SmPolicyUpdateContextData {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]models.Pcf_SMPolCtrl_SmPolicyUpdateContextData(nil), f.updates...)
}

// newRuleReportTestSession builds an established PDU session with a PCC rule bound to QFI 2,
// whose PCF is the returned stub.
func newRuleReportTestSession(t *testing.T) (*Processor, *smf_context.SMContext, *ruleReportPCF) {
	t.Helper()
	config := &factory.Config{
		Info: &factory.Info{Description: "PCC rule error report"},
		Configuration: &factory.Configuration{
			Sbi:   &factory.Sbi{},
			PFCP:  &factory.PFCP{ExternalAddr: "127.0.0.1", NodeID: "127.0.0.1"},
			T3591: &factory.TimerValue{Enable: false},
			UserPlaneInformation: factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"GNodeB": {Type: "AN"},
					"UPF1": {
						Type: "UPF", NodeID: ruleReportTestUPF, Addr: ruleReportTestUPF,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{{
							SNssai: &models.Snssai{Sst: 1, Sd: "010203"},
							DnnUpfInfoList: []*factory.DnnUpfInfoItem{{
								Dnn: ruleReportTestDNN, Pools: []*factory.UEIPPool{{Cidr: "10.62.0.0/16"}},
							}},
						}},
						InterfaceUpfInfoList: []*factory.InterfaceUpfInfoItem{{
							InterfaceType: "N3", Endpoints: []string{ruleReportTestUPF},
							NetworkInstances: []string{ruleReportTestDNN},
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

	pcf := &ruleReportPCF{}
	// PCF stub reachable with HTTP/2 over cleartext (prior knowledge), as the
	// openapi clients use for http URIs.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/sm-policies/"+ruleReportTestPolicyID+"/update") {
			http.NotFound(w, r)
			return
		}
		var update models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
		if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
			t.Errorf("decode SmPolicyUpdateContextData: %v", err)
		}
		pcf.mu.Lock()
		pcf.updates = append(pcf.updates, update)
		decision := pcf.decision
		pcf.mu.Unlock()
		if decision == "" {
			decision = "{}"
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(decision)); err != nil {
			t.Errorf("write SmPolicyDecision: %v", err)
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)

	sm := smf_context.NewSMContext("imsi-208930000001241", 6)
	t.Cleanup(func() { smf_context.RemoveSMContext(sm.Ref) })
	sm.Smf_PDUSess_SmContextCreateData = &models.Smf_PDUSess_SmContextCreateData{
		Supi: "imsi-208930000001241", PduSessionId: 6, Dnn: ruleReportTestDNN,
		SNssai: &models.Snssai{Sst: 1, Sd: "010203"},
	}
	sm.SelectedPDUSessionType = nasie.PDUSessType_IPv4
	sm.SessionRules["SessRuleId-1"] = &smf_context.SessionRule{
		DefQosQFI: 1,
		Pcf_SMPolCtrl_SessionRule: &models.Pcf_SMPolCtrl_SessionRule{
			SessRuleId:   "SessRuleId-1",
			AuthSessAmbr: &models.Ambr{Uplink: "1000 Kbps", Downlink: "1000 Kbps"},
			AuthDefQos:   &models.Pcf_SMPolCtrl_AuthorizedDefaultQos{Var5qi: 9, Arp: &models.Arp{PriorityLevel: 8}},
		},
	}
	sm.SelectedSessionRuleID = "SessRuleId-1"
	sm.DnnConfiguration = models.Udm_SDM_DnnConfiguration{
		SessionAmbr: &models.Ambr{Uplink: "1 Gbps", Downlink: "1 Gbps"},
	}
	sm.SMPolicyID = ruleReportTestPolicyID
	pcfAddr := server.Listener.Addr().(*net.TCPAddr)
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
	require.NoError(t, sm.ApplyPccRules(&models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{ruleReportTestPccRule: {
			PccRuleId: ruleReportTestPccRule, Precedence: 100,
			RefQosData: []string{ruleReportTestQosID},
			FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
				FlowDescription: "permit out 17 from 192.0.2.201/32 9999 to assigned",
				FlowDirection:   models.Pcf_SMPolCtrl_FlowDirectionRm_BIDIRECTIONAL,
			}},
		}},
		QosDecs: map[string]*models.Pcf_SMPolCtrl_QosData{ruleReportTestQosID: {
			QosId: ruleReportTestQosID, Var5qi: 9, Arp: &models.Arp{PriorityLevel: 8},
		}},
	}))
	require.Equal(t, uint8(2), sm.PCCRules[ruleReportTestPccRule].QFI)
	sm.Tunnel.UpdateANInformation(net.ParseIP("10.100.0.5").To4(), 0x42)
	sm.PFCPContext[ruleReportTestUPF].RemoteSEID = 0x1241
	sm.SetState(smf_context.Active)

	p := newEventExposureProcessor(t)
	p.SetActivePFCPClient(&ueQosModPFCPClient{cause: 1})
	return p, sm, pcf
}

// An SM policy update whose PCC rules cannot be installed is rejected with an ErrorReport
// reporting them (TS 29.512 clause 4.2.3.2): the PCF removes them and can tell the AF.
func TestPolicyUpdateNotifyReportsUninstalledPccRules(t *testing.T) {
	p, sm, _ := newRuleReportTestSession(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{
		SmPolicyDecision: &models.Pcf_SMPolCtrl_SmPolicyDecision{
			PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
				"PccRuleId-3": {
					PccRuleId: "PccRuleId-3", Precedence: 101,
					RefQosData: []string{"QosId-unknown"},
					FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
						FlowDescription: "permit out 17 from 192.0.2.203/32 9999 to assigned",
					}},
				},
			},
		},
	}, sm.Ref)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var report models.Pcf_SMPolCtrl_ErrorReport
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
	require.NotNil(t, report.Error)
	require.Equal(t, "PCC_RULE_EVENT", report.Error.Cause)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{"PccRuleId-3"},
		RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID,
	}}, report.RuleReports)
	require.NotContains(t, sm.PCCRules, "PccRuleId-3")
	require.Contains(t, sm.PCCRules, ruleReportTestPccRule)
}

// The PCC rules bound to a QoS flow the AN failed to add or modify are reported to the PCF
// as no longer enforced (TS 29.512 clause 4.2.4.15).
func TestQosFlowFailedToModifyIsReportedToPCF(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)

	transfer, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceModifyResponseTransfer{
		QosFlowFailedToAddOrModifyList: &ngapie.QosFlowListWithCause{List: []ngapie.QosFlowWithCauseItem{{
			QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 2},
			Cause: &ngapie.Cause{Choice: &ngapie.CauseRadioNetwork{
				Value: ngapie.CauseRadioNetworkPresentUnspecified,
			}},
		}}},
	})
	require.NoError(t, err)
	rec := ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP,
			N2SmInfo:     &models.RefToBinaryData{ContentId: "N2"},
		},
		BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "N2", Content: transfer},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Eventually(t, func() bool { return len(pcf.received()) == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{ruleReportTestPccRule},
		RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
	}}, pcf.received()[0].RuleReports)

	// Reported once.
	rec = ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP,
			N2SmInfo:     &models.RefToBinaryData{ContentId: "N2"},
		},
		BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "N2", Content: mustModifyResponse(t)},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	time.Sleep(100 * time.Millisecond)
	require.Len(t, pcf.received(), 1)
}

// The AN rejects the modification of an established QoS flow: it keeps the QoS flow with its
// previous parameters, so its PCC rules are reported ACTIVE (TS 29.512 clause 4.2.4.15).
func TestQosFlowModificationRejectedKeepsPccRulesActive(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	sm.AdditionalQosFlows[2].State = smf_context.QoSFlowSet
	previous := sm.QosDatas[ruleReportTestQosID]
	// The PCF modifies the QoS of the established QoS flow from 5QI 9 to 8.
	modified := func() *models.Pcf_SMPolCtrl_SmPolicyDecision {
		return &models.Pcf_SMPolCtrl_SmPolicyDecision{
			QosDecs: map[string]*models.Pcf_SMPolCtrl_QosData{ruleReportTestQosID: {
				QosId: ruleReportTestQosID, Var5qi: 8, Arp: &models.Arp{PriorityLevel: 8},
			}},
		}
	}
	require.NoError(t, sm.ApplyPccRules(modified()))
	require.Equal(t, smf_context.QoSFlowToBeModify, sm.AdditionalQosFlows[2].State)

	transfer, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceModifyResponseTransfer{
		QosFlowFailedToAddOrModifyList: &ngapie.QosFlowListWithCause{List: []ngapie.QosFlowWithCauseItem{{
			QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 2},
			Cause: &ngapie.Cause{Choice: &ngapie.CauseRadioNetwork{
				Value: ngapie.CauseRadioNetworkPresentInvalidQosCombination,
			}},
		}}},
	})
	require.NoError(t, err)
	rec := ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP,
			N2SmInfo:     &models.RefToBinaryData{ContentId: "N2"},
		},
		BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "N2", Content: transfer},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Eventually(t, func() bool { return len(pcf.received()) == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{ruleReportTestPccRule},
		RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
	}}, pcf.received()[0].RuleReports)

	// The previous QoS is retained (TS 29.512 clause 4.2.4.15): the QoS flow is kept by the AN
	// with 5QI 9, which the SMF stores again.
	sm.SMLock.Lock()
	defer sm.SMLock.Unlock()
	require.Equal(t, smf_context.QoSFlowSet, sm.AdditionalQosFlows[2].State, "kept by the AN")
	require.Equal(t, previous, sm.AdditionalQosFlows[2].QoSProfile)
	require.Equal(t, previous, sm.QosDatas[ruleReportTestQosID])

	// So the PCF provisioning the rejected QoS again modifies the QoS flow again.
	require.NoError(t, sm.ApplyPccRules(modified()))
	require.Equal(t, smf_context.QoSFlowToBeModify, sm.AdditionalQosFlows[2].State)
	buf, err := smf_context.BuildPDUSessionResourceModifyRequestTransfer(sm)
	require.NoError(t, err)
	var request ngapie.PDUSessionResourceModifyRequestTransfer
	require.NoError(t, ngapie.UnmarshalBinary(buf, &request))
	var qfis []int64
	for _, ie := range request.ProtocolIEs.List {
		if ie.QosFlowAddOrModifyRequestList != nil {
			for _, item := range ie.QosFlowAddOrModifyRequestList.List {
				qfis = append(qfis, item.QosFlowIdentifier.Value)
			}
		}
	}
	require.Equal(t, []int64{2}, qfis, "QFI 2 is in the add-or-modify list again")
}

// A new PCC rule with neither flow information nor application identifier is reported with
// MISS_FLOW_INFO (TS 29.512 clause 5.6.3.9).
func TestPolicyUpdateNotifyReportsMissingFlowInformation(t *testing.T) {
	p, sm, _ := newRuleReportTestSession(t)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{
		SmPolicyDecision: &models.Pcf_SMPolCtrl_SmPolicyDecision{
			PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
				"PccRuleId-3": {PccRuleId: "PccRuleId-3", Precedence: 101, RefQosData: []string{ruleReportTestQosID}},
			},
		},
	}, sm.Ref)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var report models.Pcf_SMPolCtrl_ErrorReport
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{"PccRuleId-3"},
		RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_MISS_FLOW_INFO,
	}}, report.RuleReports)
}

// failQosFlowSetup answers a PDU Session Resource Modify Response failing to set up QFI 2, so that
// its PCC rule is reported to the PCF.
func failQosFlowSetup(t *testing.T, p *Processor, sm *smf_context.SMContext) {
	t.Helper()
	transfer, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceModifyResponseTransfer{
		QosFlowFailedToAddOrModifyList: &ngapie.QosFlowListWithCause{List: []ngapie.QosFlowWithCauseItem{{
			QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 2},
			Cause: &ngapie.Cause{Choice: &ngapie.CauseRadioNetwork{
				Value: ngapie.CauseRadioNetworkPresentUnspecified,
			}},
		}}},
	})
	require.NoError(t, err)
	rec := ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP,
			N2SmInfo:     &models.RefToBinaryData{ContentId: "N2"},
		},
		BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "N2", Content: transfer},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// hasPccRule reports whether the SM context has the PCC rule, under the SM context lock.
func hasPccRule(sm *smf_context.SMContext, id string) bool {
	sm.SMLock.Lock()
	defer sm.SMLock.Unlock()
	_, ok := sm.PCCRules[id]
	return ok
}

// The policies the PCF updates in its response to a PCC rule report are enforced (TS 29.512
// clause 4.2.4.2): here it removes the reported PCC rule.
func TestRuleReportResponseIsEnforced(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	pcf.answer(`{"pccRules":{"` + ruleReportTestPccRule + `":null},"qosDecs":{"` + ruleReportTestQosID + `":null}}`)

	failQosFlowSetup(t, p, sm)

	require.Eventually(t, func() bool { return !hasPccRule(sm, ruleReportTestPccRule) },
		2*time.Second, 10*time.Millisecond)
	sm.SMLock.Lock()
	require.NotContains(t, sm.QosDatas, ruleReportTestQosID)
	sm.SMLock.Unlock()
	require.Len(t, pcf.received(), 1)
}

func TestRuleReportResponsePreservesSessionLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    smf_context.SMContextState
		keepRule bool
	}{
		{"establishing", smf_context.ActivePending, false},
		{"releasing", smf_context.InActivePending, true},
		{"inactive", smf_context.InActive, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm, _ := newRuleReportTestSession(t)
			sm.SetState(tc.state)
			decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
				PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{ruleReportTestPccRule: nil},
				QosDecs:  map[string]*models.Pcf_SMPolCtrl_QosData{ruleReportTestQosID: nil},
			}

			p.enforceSmPolicyUpdateResponse(sm.Ref, decision)

			require.Equal(t, tc.keepRule, hasPccRule(sm, ruleReportTestPccRule))
			require.Equal(t, tc.state, sm.State())
		})
	}
}

// An empty decision answered to a PCC rule report leaves the policies unchanged (TS 29.512
// clause 4.2.4.2, NOTE 5).
func TestRuleReportEmptyResponseKeepsPolicies(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)

	failQosFlowSetup(t, p, sm)

	require.Eventually(t, func() bool { return len(pcf.received()) == 1 }, 2*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.True(t, hasPccRule(sm, ruleReportTestPccRule))
}

// PCC rules returned to a PCC rule report that cannot be installed either are reported again, a
// bounded number of times in a row.
func TestRuleReportResponseFailingAgainIsBounded(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	pcf.answer(`{"pccRules":{"PccRuleId-3":{"pccRuleId":"PccRuleId-3","precedence":101,` +
		`"refQosData":["QosId-unknown"],"flowInfos":[{"flowDescription":` +
		`"permit out 17 from 192.0.2.203/32 9999 to assigned"}]}}}`)

	failQosFlowSetup(t, p, sm)

	require.Eventually(t, func() bool { return len(pcf.received()) == 1+maxRuleReportRounds },
		2*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	updates := pcf.received()
	require.Len(t, updates, 1+maxRuleReportRounds, "not reported endlessly")
	for _, update := range updates[1:] {
		require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
			PccRuleIds:  []string{"PccRuleId-3"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID,
		}}, update.RuleReports)
	}
	require.False(t, hasPccRule(sm, "PccRuleId-3"))
	require.True(t, hasPccRule(sm, ruleReportTestPccRule))

	// Another PCC rule failing in a decision the PCF returns to another SM policy update, e.g. an
	// access network information report, is still reported, once.
	p.enforceSmPolicyUpdateResponse(sm.Ref, ruleReportTestDecision(t,
		`"PccRuleId-5":{"pccRuleId":"PccRuleId-5","precedence":105,"refQosData":["QosId-unknown"],`+
			`"flowInfos":[{"flowDescription":"permit out 17 from 192.0.2.205/32 9999 to assigned"}]}`))
	require.Eventually(t, func() bool { return len(pcf.received()) == 2+maxRuleReportRounds },
		2*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	updates = pcf.received()
	require.Len(t, updates, 2+maxRuleReportRounds)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{"PccRuleId-5"},
		RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID,
	}}, updates[1+maxRuleReportRounds].RuleReports)
}

// failingRuleReportTestRule is a PCC rule failing with UNKNOWN_REF_ID, as the QoS data it
// refers to is unknown.
const failingRuleReportTestRule = `"PccRuleId-3":{"pccRuleId":"PccRuleId-3","precedence":101,` +
	`"refQosData":["QosId-unknown"],"flowInfos":[{"flowDescription":` +
	`"permit out 17 from 192.0.2.203/32 9999 to assigned"}]}`

// validRuleReportTestRule is a PCC rule that can be installed.
const validRuleReportTestRule = `"PccRuleId-4":{"pccRuleId":"PccRuleId-4","precedence":102,` +
	`"refQosData":["` + ruleReportTestQosID + `"],"flowInfos":[{"flowDescription":` +
	`"permit out 17 from 192.0.2.204/32 9999 to assigned"}]}`

func ruleReportTestDecision(t *testing.T, pccRules string) *models.Pcf_SMPolCtrl_SmPolicyDecision {
	t.Helper()
	decision := new(models.Pcf_SMPolCtrl_SmPolicyDecision)
	require.NoError(t, json.Unmarshal([]byte(`{"pccRules":{`+pccRules+`}}`), decision))
	return decision
}

func setRuleReportRound(sm *smf_context.SMContext, id string, code models.Pcf_SMPolCtrl_FailureCode) {
	sm.SMLock.Lock()
	defer sm.SMLock.Unlock()
	sm.RuleReportRounds = map[string]smf_context.RuleReportRound{
		id: {FailureCode: code, Count: maxRuleReportRounds},
	}
}

// A decision returned once a PCC rule is no longer reported is still enforced: the PCC rules it
// removes are removed, only the PCC rule failing again for the same reason is not reported again.
func TestRuleReportResponseEnforcedOnceBounded(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	setRuleReportRound(sm, "PccRuleId-3", models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID)

	var decision models.Pcf_SMPolCtrl_SmPolicyDecision
	require.NoError(t, json.Unmarshal([]byte(`{"pccRules":{"`+ruleReportTestPccRule+`":null,`+
		failingRuleReportTestRule+`},"qosDecs":{"`+ruleReportTestQosID+`":null}}`), &decision))
	p.enforceSmPolicyUpdateResponse(sm.Ref, &decision)

	require.False(t, hasPccRule(sm, ruleReportTestPccRule), "removal enforced")
	require.False(t, hasPccRule(sm, "PccRuleId-3"))
	time.Sleep(100 * time.Millisecond)
	require.Empty(t, pcf.received(), "not reported again")
}

// The bound applies per PCC rule and failure code: once a PCC rule is no longer reported, another
// PCC rule failing, here as it is not installed with it, is still reported (TS 29.512 clause
// 4.2.4.15).
func TestRuleReportBoundKeepsNewFailures(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	setRuleReportRound(sm, "PccRuleId-3", models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID)

	p.enforceSmPolicyUpdateResponse(sm.Ref,
		ruleReportTestDecision(t, failingRuleReportTestRule+`,`+validRuleReportTestRule))

	require.Eventually(t, func() bool { return len(pcf.received()) == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{"PccRuleId-4"},
		RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
	}}, pcf.received()[0].RuleReports)
	require.False(t, hasPccRule(sm, "PccRuleId-4"))
}

// A PCC rule no longer reported is reported again when it fails for another reason.
func TestRuleReportBoundKeepsOtherFailureCode(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	setRuleReportRound(sm, "PccRuleId-3", models.Pcf_SMPolCtrl_FailureCode_INCOR_FLOW_INFO)

	p.enforceSmPolicyUpdateResponse(sm.Ref, ruleReportTestDecision(t, failingRuleReportTestRule))

	require.Eventually(t, func() bool { return len(pcf.received()) == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{"PccRuleId-3"},
		RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID,
	}}, pcf.received()[0].RuleReports)
	sm.SMLock.Lock()
	defer sm.SMLock.Unlock()
	require.Equal(t, smf_context.RuleReportRound{
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID, Count: 1,
	}, sm.RuleReportRounds["PccRuleId-3"])
}

// The count of a PCC rule is reset once it is installed, or provided by the PCF on its own
// initiative.
func TestRuleReportBoundReset(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	setRuleReportRound(sm, "PccRuleId-4", models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL)

	p.enforceSmPolicyUpdateResponse(sm.Ref, ruleReportTestDecision(t, validRuleReportTestRule))

	require.True(t, hasPccRule(sm, "PccRuleId-4"))
	sm.SMLock.Lock()
	require.NotContains(t, sm.RuleReportRounds, "PccRuleId-4")
	sm.SMLock.Unlock()

	setRuleReportRound(sm, "PccRuleId-3", models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	p.HandleSMPolicyUpdateNotify(ginCtx, models.Pcf_SMPolCtrl_SmPolicyNotification{
		SmPolicyDecision: ruleReportTestDecision(t, failingRuleReportTestRule),
	}, sm.Ref)
	sm.SMLock.Lock()
	defer sm.SMLock.Unlock()
	require.NotContains(t, sm.RuleReportRounds, "PccRuleId-3")
	require.Empty(t, pcf.received())
}

// The policies the PCF updates in its response to an access network information report are
// enforced as well (TS 29.512 clause 4.2.4.2): here it withdraws the AN_INFO trigger.
func TestAccessNetworkInfoReportResponseIsEnforced(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	pcf.answer(`{"policyCtrlReqTriggers":["PLMN_CH"]}`)
	sm.Smf_PDUSess_SmContextCreateData.UeLocation = &models.UserLocation{NrLocation: &models.NrLocation{
		Tai: &models.Tai{PlmnId: &models.PlmnId{Mcc: "208", Mnc: "93"}, Tac: "000001"},
	}}
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		SuppFeat: smf_context.SmPolicySuppFeat,
		PolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO,
		},
		LastReqRuleData: []models.Pcf_SMPolCtrl_RequestedRuleData{{
			RefPccRuleIds: []string{ruleReportTestPccRule},
			ReqData: []models.Pcf_SMPolCtrl_RequestedRuleDataType{
				models.Pcf_SMPolCtrl_RequestedRuleDataType_USER_LOC_INFO,
			},
		}},
	}
	sm.SMLock.Lock()
	sm.RecordSmPolicyDecision(decision)
	p.reportAccessNetworkInfo(sm, decision)
	sm.SMLock.Unlock()

	require.Eventually(t, func() bool {
		sm.SMLock.Lock()
		defer sm.SMLock.Unlock()
		return !sm.AnInfoTriggerSet
	}, 2*time.Second, 10*time.Millisecond)
	require.Len(t, pcf.received(), 1, "the access network information report")
	require.True(t, hasPccRule(sm, ruleReportTestPccRule))
}

// mustModifyResponse is a PDU Session Resource Modify Response Transfer with no failed QoS flow.
func mustModifyResponse(t *testing.T) []byte {
	t.Helper()
	transfer, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceModifyResponseTransfer{
		QosFlowAddOrModifyResponseList: &ngapie.QosFlowAddOrModifyResponseList{
			List: []ngapie.QosFlowAddOrModifyResponseItem{{QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 2}}},
		},
	})
	require.NoError(t, err)
	return transfer
}

// pccRulesState is what ApplyPccRules changes in an SM context, to check that a decision that
// fails leaves it unchanged.
type pccRulesState struct {
	pccRules    map[string]*smf_context.PCCRule
	datapaths   map[string]*smf_context.DataPath
	pathPool    []int64
	toBeRemoved int
	qosFlows    map[uint8]*smf_context.QoSFlow
	qosDatas    map[string]*models.Pcf_SMPolCtrl_QosData
	pdrStates   []smf_context.RuleState
}

func capturePccRulesState(sm *smf_context.SMContext) pccRulesState {
	state := pccRulesState{
		pccRules:    maps.Clone(sm.PCCRules),
		datapaths:   make(map[string]*smf_context.DataPath),
		toBeRemoved: len(sm.DataPathToBeRemoved),
		qosFlows:    maps.Clone(sm.AdditionalQosFlows),
		qosDatas:    maps.Clone(sm.QosDatas),
	}
	for id, pcc := range sm.PCCRules {
		state.datapaths[id] = pcc.Datapath
		for node := pcc.Datapath.FirstDPNode; node != nil; node = node.Next() {
			for _, tunnel := range []*smf_context.GTPTunnel{node.UpLinkTunnel, node.DownLinkTunnel} {
				if tunnel != nil && tunnel.PDR != nil {
					state.pdrStates = append(state.pdrStates, tunnel.PDR.State)
				}
			}
		}
	}
	state.pathPool = slices.Sorted(maps.Keys(sm.Tunnel.DataPathPool))
	return state
}

// A decision modifying an installed PCC rule and adding a PCC rule that fails leaves the SM
// context unchanged, whatever the order the PCC rules are processed in: the modified PCC rule
// keeps its previous definition, as reported (TS 29.512 clauses 4.2.3.16 and 4.2.4.15).
func TestApplyPccRulesFailureLeavesInstalledRulesUnchanged(t *testing.T) {
	failing := map[string]struct {
		rule     *models.Pcf_SMPolCtrl_PccRule
		trafCont map[string]*models.Pcf_SMPolCtrl_TrafficControlData
		qos      map[string]*models.Pcf_SMPolCtrl_QosData
		code     models.Pcf_SMPolCtrl_FailureCode
	}{
		// found before anything is changed
		"unknown QoS data": {
			rule: &models.Pcf_SMPolCtrl_PccRule{
				PccRuleId: "PccRuleId-3", Precedence: 101, RefQosData: []string{"QosId-unknown"},
				FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
					FlowDescription: "permit out 17 from 192.0.2.203/32 9999 to assigned",
				}},
			},
			code: models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID,
		},
		"application without PFD": {
			rule: &models.Pcf_SMPolCtrl_PccRule{PccRuleId: "PccRuleId-3", Precedence: 101, AppId: "app-unknown"},
			code: models.Pcf_SMPolCtrl_FailureCode_APP_ID_ERR,
		},
		// found while its data path is created, after the other PCC rule may have been modified
		"no user plane path": {
			rule: &models.Pcf_SMPolCtrl_PccRule{
				PccRuleId: "PccRuleId-3", Precedence: 101,
				RefQosData: []string{"QosId-3"}, RefTcData: []string{"TcId-3"},
				FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
					FlowDescription: "permit out 17 from 192.0.2.203/32 9999 to assigned",
				}},
			},
			trafCont: map[string]*models.Pcf_SMPolCtrl_TrafficControlData{"TcId-3": {
				TcId: "TcId-3", RouteToLocs: []models.RouteToLocation{{Dnai: "dnai-unknown"}},
			}},
			qos: map[string]*models.Pcf_SMPolCtrl_QosData{"QosId-3": {
				QosId: "QosId-3", Var5qi: 7, Arp: &models.Arp{PriorityLevel: 8},
			}},
			code: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		},
	}
	for name, failure := range failing {
		t.Run(name, func(t *testing.T) {
			// PCC rules are processed in map order: repeat to cover both orders.
			for range 20 {
				_, sm, _ := newRuleReportTestSession(t)
				sm.AdditionalQosFlows[2].State = smf_context.QoSFlowSet
				installed := *sm.PCCRules[ruleReportTestPccRule].Pcf_SMPolCtrl_PccRule
				installed.FlowInfos = []models.Pcf_SMPolCtrl_FlowInformation{{
					FlowDescription: "permit out 17 from 192.0.2.202/32 9999 to assigned",
				}}
				qosDecs := map[string]*models.Pcf_SMPolCtrl_QosData{ruleReportTestQosID: {
					QosId: ruleReportTestQosID, Var5qi: 8, Arp: &models.Arp{PriorityLevel: 8},
				}}
				maps.Copy(qosDecs, failure.qos)
				decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
					PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
						ruleReportTestPccRule: &installed,
						"PccRuleId-3":         failure.rule,
					},
					QosDecs:       qosDecs,
					TraffContDecs: failure.trafCont,
				}
				before := capturePccRulesState(sm)

				err := sm.ApplyPccRules(decision)

				var ruleErr *smf_context.PccRuleError
				require.ErrorAs(t, err, &ruleErr)
				require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{
					{
						PccRuleIds:  []string{"PccRuleId-3"},
						RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
						FailureCode: failure.code,
					},
					{
						PccRuleIds:  []string{ruleReportTestPccRule},
						RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
						FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
					},
				}, ruleErr.RuleReports)
				require.Equal(t, before, capturePccRulesState(sm), "the SM context is unchanged")
				require.Equal(t, int32(9), sm.AdditionalQosFlows[2].QoSProfile.Var5qi)

				// Without the failing PCC rule, the modification is enforced.
				delete(decision.PccRules, "PccRuleId-3")
				require.NoError(t, sm.ApplyPccRules(decision))
				require.Equal(t, smf_context.QoSFlowToBeModify, sm.AdditionalQosFlows[2].State)
				require.Equal(t, int32(8), sm.AdditionalQosFlows[2].QoSProfile.Var5qi)
				require.Len(t, sm.DataPathToBeRemoved, 1, "the previous data path is retired")
				sm.PostRemoveDataPath()
			}
		})
	}
}

// A decision modifying the QoS data a PCC rule refers to and adding a PCC rule that fails reports
// the modified PCC rule too, which keeps its previous definition.
func TestApplyPccRulesFailureReportsRulesModifiedByTheirData(t *testing.T) {
	_, sm, _ := newRuleReportTestSession(t)
	before := capturePccRulesState(sm)

	err := sm.ApplyPccRules(&models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{"PccRuleId-3": {
			PccRuleId: "PccRuleId-3", Precedence: 101, RefQosData: []string{"QosId-unknown"},
			FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
				FlowDescription: "permit out 17 from 192.0.2.203/32 9999 to assigned",
			}},
		}},
		QosDecs: map[string]*models.Pcf_SMPolCtrl_QosData{ruleReportTestQosID: {
			QosId: ruleReportTestQosID, Var5qi: 8, Arp: &models.Arp{PriorityLevel: 8},
		}},
	})

	var ruleErr *smf_context.PccRuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{
		{
			PccRuleIds:  []string{"PccRuleId-3"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID,
		},
		{
			PccRuleIds:  []string{ruleReportTestPccRule},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		},
	}, ruleErr.RuleReports)
	require.Equal(t, before, capturePccRulesState(sm))
}

// A data path partly activated for a PCC rule that fails (here, no PDR left for its downlink
// tunnel) is released: its PDRs are not provided to the UPF with the next PFCP modification.
func TestApplyPccRulesFailureReleasesPartlyActivatedDataPath(t *testing.T) {
	_, sm, _ := newRuleReportTestSession(t)
	var upf *smf_context.UPF
	for _, node := range smf_context.GetUserPlaneInformation().UPFs {
		upf = node.UPF
	}
	pfcpPDRs := func() []uint16 {
		return slices.Sorted(maps.Keys(sm.PFCPContext[ruleReportTestUPF].PDRs))
	}
	before := pfcpPDRs()

	// Leave a single PDR available on the UPF: the uplink tunnel gets it, not the downlink one.
	var allocated []*smf_context.PDR
	t.Cleanup(func() {
		for _, pdr := range allocated {
			require.NoError(t, upf.RemoveFAR(pdr.FAR))
			require.NoError(t, upf.RemovePDR(pdr))
		}
	})
	for {
		pdr, err := upf.AddPDR()
		if err != nil {
			break
		}
		allocated = append(allocated, pdr)
	}
	last := allocated[len(allocated)-1]
	allocated = allocated[:len(allocated)-1]
	require.NoError(t, upf.RemoveFAR(last.FAR))
	require.NoError(t, upf.RemovePDR(last))

	err := sm.ApplyPccRules(&models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{"PccRuleId-3": {
			PccRuleId: "PccRuleId-3", Precedence: 101, RefQosData: []string{"QosId-3"},
			FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
				FlowDescription: "permit out 17 from 192.0.2.203/32 9999 to assigned",
			}},
		}},
		QosDecs: map[string]*models.Pcf_SMPolCtrl_QosData{"QosId-3": {
			QosId: "QosId-3", Var5qi: 7, Arp: &models.Arp{PriorityLevel: 8},
		}},
	})

	var ruleErr *smf_context.PccRuleError
	require.ErrorAs(t, err, &ruleErr)
	require.Equal(t, models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL, ruleErr.RuleReports[0].FailureCode)
	require.Equal(t, before, pfcpPDRs(), "no PDR of the failed rule is provided to the UPF")
	pdr, err := upf.AddPDR()
	require.NoError(t, err, "the PDR of the uplink tunnel is released")
	allocated = append(allocated, pdr)
}

// A decision removing a PCC rule and adding a PCC rule that fails still removes the PCC rule and
// its QoS data: the removal of a PCC rule shall never fail (TS 29.512 clauses 4.2.3.16 and
// 4.2.4.15). Only the failing PCC rule is reported.
func TestPolicyUpdateNotifyRemovalIsEnforcedWhenAnotherRuleFails(t *testing.T) {
	for range 20 { // PCC rules are processed in map order
		p, sm, _ := newRuleReportTestSession(t)
		removedPath := sm.PCCRules[ruleReportTestPccRule].Datapath

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{
			SmPolicyDecision: &models.Pcf_SMPolCtrl_SmPolicyDecision{
				PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
					ruleReportTestPccRule: nil,
					"PccRuleId-3": {
						PccRuleId: "PccRuleId-3", Precedence: 101,
						RefQosData: []string{"QosId-unknown"},
						FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
							FlowDescription: "permit out 17 from 192.0.2.203/32 9999 to assigned",
						}},
					},
				},
				QosDecs: map[string]*models.Pcf_SMPolCtrl_QosData{ruleReportTestQosID: nil},
			},
		}, sm.Ref)

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		var report models.Pcf_SMPolCtrl_ErrorReport
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
		require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
			PccRuleIds:  []string{"PccRuleId-3"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID,
		}}, report.RuleReports)

		sm.SMLock.Lock()
		require.NotContains(t, sm.PCCRules, ruleReportTestPccRule, "the removed PCC rule is not enforced")
		require.NotContains(t, sm.PCCRules, "PccRuleId-3")
		require.Contains(t, sm.DataPathToBeRemoved, removedPath.PathID,
			"its rules are removed from the UPF with the next PFCP modification")
		require.NotContains(t, sm.AdditionalQosFlows, uint8(2), "the QoS data is deleted")
		sm.SMLock.Unlock()
	}
}

// The AN rejects a whole PDU session resource modification (PDU Session Resource Modify
// Unsuccessful Transfer, TS 38.413 clause 8.2.3.2): the PCC rules of the QoS flows to set up are
// reported INACTIVE, those of the established QoS flows to modify ACTIVE, with their previous QoS
// restored (TS 29.512 clause 4.2.4.15).
func TestQosFlowModifyUnsuccessfulIsReportedToPCF(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	sm.AdditionalQosFlows[2].State = smf_context.QoSFlowSet
	previous := sm.QosDatas[ruleReportTestQosID]
	// The PCF modifies the QoS of the established QoS flow 2 and adds a PCC rule with a new QoS flow.
	require.NoError(t, sm.ApplyPccRules(&models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{"PccRuleId-3": {
			PccRuleId: "PccRuleId-3", Precedence: 101, RefQosData: []string{"QosId-3"},
			FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{
				FlowDescription: "permit out 17 from 192.0.2.203/32 9999 to assigned",
			}},
		}},
		QosDecs: map[string]*models.Pcf_SMPolCtrl_QosData{
			ruleReportTestQosID: {QosId: ruleReportTestQosID, Var5qi: 8, Arp: &models.Arp{PriorityLevel: 8}},
			"QosId-3":           {QosId: "QosId-3", Var5qi: 7, Arp: &models.Arp{PriorityLevel: 8}},
		},
	}))
	newQFI := sm.PCCRules["PccRuleId-3"].QFI
	require.Equal(t, smf_context.QoSFlowToBeModify, sm.AdditionalQosFlows[2].State)
	require.Equal(t, smf_context.QoSFlowUnset, sm.AdditionalQosFlows[newQFI].State)

	transfer, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceModifyUnsuccessfulTransfer{
		Cause: &ngapie.Cause{Choice: &ngapie.CauseRadioNetwork{
			Value: ngapie.CauseRadioNetworkPresentUnspecified,
		}},
	})
	require.NoError(t, err)
	rec := ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_FAIL,
			N2SmInfo:     &models.RefToBinaryData{ContentId: "N2"},
		},
		BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "N2", Content: transfer},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Eventually(t, func() bool { return len(pcf.received()) == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{
		{
			PccRuleIds:  []string{"PccRuleId-3"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		},
		{
			PccRuleIds:  []string{ruleReportTestPccRule},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		},
	}, pcf.received()[0].RuleReports)

	sm.SMLock.Lock()
	defer sm.SMLock.Unlock()
	require.Equal(t, smf_context.QoSFlowSet, sm.AdditionalQosFlows[2].State, "kept by the AN")
	require.Equal(t, previous, sm.AdditionalQosFlows[2].QoSProfile)
	require.Equal(t, previous, sm.QosDatas[ruleReportTestQosID])
}

// TS 29.512 V17.11.0 clauses 4.2.3.16 and 4.2.6.2.6.2: report only failed
// routes on partial success, preserving an active rule on failed modification.
func TestRouteInfoPolicyUpdate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		good      bool
		rejectUPF bool
		status    int
	}{
		{"partial", true, false, http.StatusOK},
		{"all failed", false, false, http.StatusBadRequest},
		{"UPF rejected", true, true, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm, _ := newRuleReportTestSession(t)
			old := sm.PCCRules[ruleReportTestPccRule]
			client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
			if tc.rejectUPF {
				client.cause = ie.CauseRequestRejected
			}
			p.SetActivePFCPClient(client)
			var decision models.Pcf_SMPolCtrl_SmPolicyDecision
			require.NoError(t, json.Unmarshal([]byte(`{
				"pccRules":{
					"good":{"pccRuleId":"good","precedence":102,
						"flowInfos":[{"flowDescription":"permit out 17 from 192.0.2.204/32 9999 to assigned"}]},
					"new":{"pccRuleId":"new","precedence":101,"refTcData":["tc"],
						"flowInfos":[{"flowDescription":"permit out 17 from 192.0.2.203/32 9999 to assigned"}]}
				},
				"traffContDecs":{"tc":{"tcId":"tc","routeToLocs":[
					{"dnai":"mec","routeInfo":{"ipv6Addr":"2001:db8::10","portNumber":5000}}]}}
			}`), &decision))
			modified := *old.Pcf_SMPolCtrl_PccRule
			modified.RefTcData = []string{"tc"}
			decision.PccRules[ruleReportTestPccRule] = &modified
			// TS 29.512 V17.11.0 clause 4.2.4.14: neither rejected change
			// may be counted as a successful resource allocation.
			decision.LastReqRuleData = []models.Pcf_SMPolCtrl_RequestedRuleData{{
				RefPccRuleIds: []string{"new", ruleReportTestPccRule},
				ReqData:       []models.Pcf_SMPolCtrl_RequestedRuleDataType{"SUCC_RES_ALLO"},
			}}
			if !tc.good {
				delete(decision.PccRules, "good")
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
			p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{SmPolicyDecision: &decision}, sm.Ref)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, tc.good, len(client.sent()) > 0)
			require.Nil(t, sm.PendingPolicyAllocation)
			require.Same(t, old, sm.PCCRules[ruleReportTestPccRule])
			require.NotContains(t, sm.PCCRules, "new")
			require.NotContains(t, sm.TrafficControlDatas, "tc")
			require.Equal(t, tc.status == http.StatusOK, sm.PCCRules["good"] != nil)
			if tc.rejectUPF {
				return
			}
			var reports []models.Pcf_SMPolCtrl_RuleReport
			if tc.good {
				var partial []models.Pcf_SMPolCtrl_PartialSuccessReport
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &partial))
				require.Len(t, partial, 1)
				require.Equal(t, models.Pcf_SMPolCtrl_FailureCause_PCC_RULE_EVENT, partial[0].FailureCause)
				reports = partial[0].RuleReports
			} else {
				var failure models.Pcf_SMPolCtrl_ErrorReport
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &failure))
				require.NotNil(t, failure.Error)
				require.Equal(t, "PCC_RULE_EVENT", failure.Error.Cause)
				reports = failure.RuleReports
			}
			require.ElementsMatch(t, []models.Pcf_SMPolCtrl_RuleReport{
				{PccRuleIds: []string{"new"}, RuleStatus: "INACTIVE", FailureCode: "DNAI_STEERING_ERROR"},
				{PccRuleIds: []string{ruleReportTestPccRule}, RuleStatus: "ACTIVE", FailureCode: "DNAI_STEERING_ERROR"},
			}, reports)
		})
	}
}
