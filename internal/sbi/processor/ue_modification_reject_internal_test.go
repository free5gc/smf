package processor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/nas/message"
	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/factory"
)

const ueModRule = "PccRuleId-2"

func requireUEFailure(
	t *testing.T, reports <-chan []models.Pcf_SMPolCtrl_RuleReport, status models.Pcf_SMPolCtrl_RuleStatus,
) {
	t.Helper()
	select {
	case report := <-reports:
		require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
			PccRuleIds: []string{ueModRule}, RuleStatus: status,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		}}, report)
	case <-time.After(time.Second):
		t.Fatal("missing PCF failure report")
	}
}

func TestUEModificationRejectNewRule(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	reports := make(chan []models.Pcf_SMPolCtrl_RuleReport, 2)
	p, sm := newUEQosModSessionWithDecision(t, client, ueQosModTestDecision(), reports)
	factory.SmfConfig.Configuration.T3591 = &factory.TimerValue{Enable: true, ExpireTime: time.Hour}
	t.Cleanup(sm.StopT3591)
	_, gsm, _ := updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	cmd := gsm.(*message.PDUSessModCmd)
	require.NotNil(t, sm.T3591)
	require.Len(t, client.sent(), 1)
	receivePolicyAllocationN2(t, p, sm)
	receivePolicyAllocationN1(t, p, sm, true, cmd.PTI)
	require.Nil(t, sm.T3591)
	require.Equal(t, smf_context.Active, sm.State())
	requests := client.sent()
	require.Len(t, requests, 2, "missing compensating N4 Session Modification")
	install, undo := requests[0], requests[1]
	require.Equal(t, install.SEID(), undo.SEID())
	requireRemovedRules(t, install.CreatePDR, undo.RemovePDR, (*ie.IE).PDRID)
	requireRemovedRules(t, install.CreateFAR, undo.RemoveFAR, (*ie.IE).FARID)
	requireRemovedRules(t, install.CreateQER, undo.RemoveQER, (*ie.IE).QERID)
	requireRemovedRules(t, install.CreateURR, undo.RemoveURR, (*ie.IE).URRID)
	require.Empty(t, sm.PCCRules)
	require.Empty(t, sm.AdditionalQosFlows)
	require.Empty(t, sm.QosDatas)
	require.Empty(t, sm.ChargingData)
	require.Empty(t, sm.PCCRuleIDToQoSRuleID)
	require.Empty(t, sm.PacketFilterIDToNASPFID)
	require.Len(t, sm.Tunnel.DataPathPool, 1)
	requireUEFailure(t, reports, models.Pcf_SMPolCtrl_RuleStatus_INACTIVE)
	receivePolicyAllocationN1(t, p, sm, true, cmd.PTI)
	require.Len(t, client.sent(), 2)
}

func installPreviousUEModRule(t *testing.T, p *Processor, sm *smf_context.SMContext) {
	t.Helper()
	old := ueQosModTestDecision()
	old.QosDecs[ueQosModTestQosID].MaxbrUl = ueQosModTestRate2M
	old.QosDecs[ueQosModTestQosID].MaxbrDl = ueQosModTestRate3M
	old.PccRules[ueModRule].Precedence = 123
	require.NoError(t, sm.ApplyPccRules(&old))
	require.True(t, p.ActivateUPFSession(sm, nil))
	sm.AdditionalQosFlows[2].State = smf_context.QoSFlowSet
	nasID, err := sm.QoSRuleIDGenerator.Allocate()
	require.NoError(t, err)
	sm.PCCRuleIDToQoSRuleID[ueModRule] = uint8(nasID)
}

func TestUEModificationRejectExistingRule(t *testing.T) {
	for name, dataOnly := range map[string]bool{"new QoS reference": false, "QoS data only": true} {
		t.Run(name, func(t *testing.T) {
			client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
			reports := make(chan []models.Pcf_SMPolCtrl_RuleReport, 2)
			decision := ueQosModTestDecision()
			qos := decision.QosDecs[ueQosModTestQosID]
			qos.MaxbrUl, qos.MaxbrDl = ueQosModTestRate4M, ueQosModTestRate4M
			if dataOnly {
				decision.PccRules = nil
			} else {
				qos.QosId = "replacement"
				decision.QosDecs = map[string]*models.Pcf_SMPolCtrl_QosData{qos.QosId: qos}
				decision.PccRules[ueModRule].RefQosData = []string{qos.QosId}
			}
			decision.SessRules = map[string]*models.Pcf_SMPolCtrl_SessionRule{ueQosModTestRule: {
				SessRuleId: ueQosModTestRule, AuthSessAmbr: &models.Ambr{Uplink: ueQosModTestRate4M, Downlink: ueQosModTestRate4M},
			}}
			p, sm := newUEQosModSessionWithDecision(t, client, decision, reports)
			installPreviousUEModRule(t, p, sm)
			original := sm.PCCRules[ueModRule]
			nasID := sm.PCCRuleIDToQoSRuleID[ueModRule]
			session := sm.SelectedSessionRule().Pcf_SMPolCtrl_SessionRule
			_, gsm, _ := updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
			require.Equal(t, ueQosModTestRate4M, sm.QosDatas[qos.QosId].MaxbrUl)
			receivePolicyAllocationN2(t, p, sm)
			receivePolicyAllocationN1(t, p, sm, true, gsm.ProcedureTransactionID())
			require.Equal(t, original.Pcf_SMPolCtrl_PccRule, sm.PCCRules[ueModRule].Pcf_SMPolCtrl_PccRule)
			require.Equal(t, original.QFI, sm.PCCRules[ueModRule].QFI)
			require.Equal(t, nasID, sm.PCCRuleIDToQoSRuleID[ueModRule])
			require.Equal(t, session, sm.SelectedSessionRule().Pcf_SMPolCtrl_SessionRule)
			require.Len(t, sm.AdditionalQosFlows, 1)
			require.Equal(t, smf_context.QoSFlowSet, sm.AdditionalQosFlows[2].State)
			require.Equal(t, ueQosModTestRate2M, sm.AdditionalQosFlows[2].QoSProfile.MaxbrUl)
			require.Equal(t, ueQosModTestRate3M, sm.QosDatas[ueQosModTestQosID].MaxbrDl)
			requests := client.sent()
			require.Len(t, requests, 3)
			require.Len(t, requests[2].CreatePDR, 4)
			require.Len(t, requests[2].RemovePDR, 4)
			require.Contains(t, createdQFIs(t, requests[2]), uint8(2))
			requireUEFailure(t, reports, models.Pcf_SMPolCtrl_RuleStatus_ACTIVE)
		})
	}
}

func TestUEModificationRejectRetainsRemoval(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	decision := models.Pcf_SMPolCtrl_SmPolicyDecision{PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{ueModRule: nil}}
	p, sm := newUEQosModSessionWithDecision(t, client, decision, nil)
	installPreviousUEModRule(t, p, sm)
	id := sm.PCCRuleIDToQoSRuleID[ueModRule]
	_, gsm, _ := updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	receivePolicyAllocationN1(t, p, sm, true, gsm.ProcedureTransactionID())
	require.Empty(t, sm.PCCRules)
	require.Empty(t, sm.AdditionalQosFlows)
	require.Len(t, client.sent(), 2)
	require.Equal(t, id, sm.PendingQoSRuleRemovals[ueModRule])
	_, gsm, _ = updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	rules := gsm.(*message.PDUSessModCmd).AuthoQosRules.Rules
	require.Len(t, rules, 1)
	require.Equal(t, id, rules[0].RuleId)
	require.Equal(t, nasie.OpCode_DelExistingQosRule, rules[0].OpCode)
	receivePolicyAllocationN1(t, p, sm, false, gsm.ProcedureTransactionID())
	require.Empty(t, sm.PCCRuleIDToQoSRuleID)
	require.Empty(t, sm.PendingQoSRuleRemovals)
}

func TestUEModificationReplyCorrelation(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	p, sm := newUEQosModTestSession(t, client)
	factory.SmfConfig.Configuration.T3591 = &factory.TimerValue{Enable: true, ExpireTime: time.Hour}
	t.Cleanup(sm.StopT3591)
	_, gsm, _ := updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	pti := gsm.ProcedureTransactionID()
	timer := sm.T3591
	require.NotNil(t, timer)
	for _, msg := range []message.GSMMessage{
		&message.PDUSessModCmdRej{PTI: pti + 1, PDUSessId: 5, Cause5GSM: &nasie.Cause5GSM{Value: 83}},
		&message.PDUSessModComplete{PTI: 0, PDUSessId: 5},
		&message.PDUSessModCmdRej{PTI: pti, PDUSessId: 6, Cause5GSM: &nasie.Cause5GSM{Value: 83}},
		&message.PDUSessModReq{PTI: pti + 1, PDUSessId: 5},
	} {
		nas, err := msg.MarshalBinary()
		require.NoError(t, err)
		rec := ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
			JsonData: &models.Smf_PDUSess_SmContextUpdateData{}, BinaryDataN1SmMessage: related("GSM_NAS", nas),
		})
		require.Equal(t, http.StatusOK, rec.Code)
		if msg.PDUSessionID() == 5 && msg.MsgType() != message.MsgTypePDUSessModReq {
			var response models.UpdateSmContextResponse200
			require.NoError(t, openapi.Deserialize(&response, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
			status, parseErr := message.ParseGSM(response.BinaryDataN1SmMessage.Content)
			require.NoError(t, parseErr)
			require.Equal(t, nasie.Cause5GSM_PTIMismatch, status.(*message.Status5GSM).Cause5GSM.Value)
		}
		require.Same(t, timer, sm.T3591)
		require.Equal(t, pti, sm.PendingUEModification.PTI)
	}
	receivePolicyAllocationN1(t, p, sm, false, pti)
	require.Nil(t, sm.T3591)
	require.Nil(t, sm.PendingUEModification)
	receivePolicyAllocationN1(t, p, sm, true, pti)
	require.Contains(t, sm.PCCRules, ueModRule)
	require.Len(t, client.sent(), 1)
}

func requireRemovedRules[T uint16 | uint32](
	t *testing.T, created, removed []*ie.IE, ruleID func(*ie.IE) (T, error),
) {
	t.Helper()
	ids := func(rules []*ie.IE) []T {
		var result []T
		for _, rule := range rules {
			id, err := ruleID(rule)
			require.NoError(t, err)
			result = append(result, id)
		}
		return result
	}
	require.NotEmpty(t, created)
	require.ElementsMatch(t, ids(created), ids(removed))
}

func TestUEModificationRejectCompensationFailure(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	reports := make(chan []models.Pcf_SMPolCtrl_RuleReport, 2)
	p, sm := newUEQosModSessionWithDecision(t, client, ueQosModTestDecision(), reports)
	installPreviousUEModRule(t, p, sm)
	_, gsm, _ := updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	client.cause = ie.CauseRequestRejected
	receivePolicyAllocationN1(t, p, sm, true, gsm.ProcedureTransactionID())
	require.Len(t, client.sent(), 3)
	_, recovering := p.pfcpRecoveries.Load(sm)
	require.True(t, recovering)
	require.NotEmpty(t, sm.DataPathToBeRemoved)
	requireUEFailure(t, reports, models.Pcf_SMPolCtrl_RuleStatus_INACTIVE)
}

func TestUEModificationT3591(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	reports := make(chan []models.Pcf_SMPolCtrl_RuleReport, 2)
	p, sm := newUEQosModSessionWithDecision(t, client, ueQosModTestDecision(), reports)
	var retries atomic.Int32
	amf := newQoSAllocationTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		retries.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(models.Amf_Comm_N1N2MessageTransferRspData{
			Cause: models.Amf_Comm_N1N2MessageTransferCause_N1_N2_TRANSFER_INITIATED,
		}); err != nil {
			t.Errorf("AMF response: %v", err)
		}
	})
	sm.CommunicationClientApiPrefix = amf.URL
	factory.SmfConfig.Configuration.T3591 = &factory.TimerValue{Enable: true, ExpireTime: 30 * time.Millisecond}
	t.Cleanup(func() {
		sm.SMLock.Lock()
		defer sm.SMLock.Unlock()
		sm.StopT3591()
	})
	updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	requireUEFailure(t, reports, models.Pcf_SMPolCtrl_RuleStatus_INACTIVE)
	sm.SMLock.Lock()
	defer sm.SMLock.Unlock()
	require.EqualValues(t, 4, retries.Load())
	require.Nil(t, sm.T3591)
	require.Nil(t, sm.PendingUEModification)
	require.Empty(t, sm.PCCRules)
	require.Len(t, client.sent(), 2)
}

func TestUEModificationRejectAfterRANFailure(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	reports := make(chan []models.Pcf_SMPolCtrl_RuleReport, 2)
	p, sm := newUEQosModSessionWithDecision(t, client, ueQosModTestDecision(), reports)
	_, gsm, _ := updateSMContextWithUEModification(t, p, sm, httptest.NewRecorder())
	transfer, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceModifyResponseTransfer{
		QosFlowFailedToAddOrModifyList: &ngapie.QosFlowListWithCause{
			List: []ngapie.QosFlowWithCauseItem{{
				QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 2},
				Cause: &ngapie.Cause{Choice: &ngapie.CauseRadioNetwork{
					Value: ngapie.CauseRadioNetworkPresentUnspecified,
				}},
			}},
		},
	})
	require.NoError(t, err)
	rec := ueQosModUpdateSMContext(t, p, sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP,
		},
		BinaryDataN2SmInformation: related("PDU_RES_MOD_RSP", transfer),
	})
	require.Equal(t, http.StatusOK, rec.Code)
	requireUEFailure(t, reports, models.Pcf_SMPolCtrl_RuleStatus_INACTIVE)
	receivePolicyAllocationN1(t, p, sm, true, gsm.ProcedureTransactionID())
	require.Len(t, client.sent(), 2)
	require.Empty(t, sm.PCCRules)
	select {
	case report := <-reports:
		t.Fatalf("duplicate failure report: %v", report)
	case <-time.After(50 * time.Millisecond):
	}
}
