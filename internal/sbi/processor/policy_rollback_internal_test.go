package processor

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func TestSMPolicyUpdateNotifyRestoresPolicy(t *testing.T) {
	for _, failure := range []string{"rejected", "dependent-data"} {
		t.Run(failure, func(t *testing.T) {
			client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
			p, sm := newUEQosModTestSession(t, client)
			var original models.Pcf_SMPolCtrl_SmPolicyDecision
			require.NoError(t, json.Unmarshal([]byte(`{
  "pccRules":{"rollback-rule":{"pccRuleId":"rollback-rule","precedence":100,
    "refQosData":["rollback-qos"],"refChgData":["rollback-chg"],
    "flowInfos":[{"flowDescription":"permit out 17 from 192.0.2.201/32 9999 to assigned",
    "flowDirection":"BIDIRECTIONAL"}]}},
  "qosDecs":{"rollback-qos":{"qosId":"rollback-qos","5qi":9,"arp":{"priorityLevel":8}}},
  "chgDecs":{"rollback-chg":{"chgId":"rollback-chg","ratingGroup":2,"offline":true}}
 }`), &original))
			require.NoError(t, sm.ApplyPccRules(&original))
			require.True(t, p.ActivateUPFSession(sm, nil))
			sm.PostRemoveDataPath()
			oldPCC := sm.PCCRules["rollback-rule"].Pcf_SMPolCtrl_PccRule
			oldPath := sm.PCCRules["rollback-rule"].Datapath
			oldSession := sm.SessionRules[ueQosModTestRule].Pcf_SMPolCtrl_SessionRule
			modifiedPCC := *oldPCC
			modifiedPCC.Precedence = 200
			modifiedSession := *oldSession
			modifiedSession.AuthSessAmbr = &models.Ambr{Uplink: "2000 Kbps", Downlink: "2000 Kbps"}
			client.cause = ie.CauseRequestRejected
			beforeRequests := len(client.sent())
			oldPaths := maps.Clone(sm.Tunnel.DataPathPool)
			oldPDRs := maps.Clone(sm.PFCPContext[ueQosModTestUPF].PDRs)
			oldCharging := maps.Clone(sm.ChargingInfo)
			oldUrrPDRs := map[uint32][]uint16{}
			for id, entry := range sm.UrrTable[oldPath.FirstDPNode.UPF.UUID()] {
				oldUrrPDRs[id] = slices.Clone(entry.PDRIDs)
			}
			decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
				PccRules:  map[string]*models.Pcf_SMPolCtrl_PccRule{"rollback-rule": &modifiedPCC},
				SessRules: map[string]*models.Pcf_SMPolCtrl_SessionRule{ueQosModTestRule: &modifiedSession},
			}
			changed := *sm.QosDatas["rollback-qos"]
			changed.MaxbrUl, changed.MaxbrDl = "3000 Kbps", "3000 Kbps"
			decision.QosDecs = map[string]*models.Pcf_SMPolCtrl_QosData{"rollback-qos": &changed}
			if failure == "dependent-data" {
				decision.PccRules = nil
			}
			oldQERs := map[*smf_context.QER]bool{}
			for _, pdr := range oldPDRs {
				for _, qer := range pdr.QER {
					oldQERs[qer] = true
				}
			}
			reserved := map[*smf_context.QER]bool{}
			client.onRequest = func() {
				for id, pdr := range sm.PFCPContext[ueQosModTestUPF].PDRs {
					if oldPDRs[id] == nil {
						for _, qer := range pdr.QER {
							if !oldQERs[qer] {
								reserved[qer] = true
							}
						}
					}
				}
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/update", nil)
			p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{
				SmPolicyDecision: decision,
			}, sm.Ref)
			c.Writer.WriteHeaderNow()
			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			require.Greater(t, len(client.sent()), beforeRequests, "must exercise a rejected N4 update")
			t.Logf("observed after failed update: PCC precedence=%d, session AMBR=%+v, retired paths=%d",
				sm.PCCRules["rollback-rule"].Precedence, sm.SessionRules[ueQosModTestRule].AuthSessAmbr,
				len(sm.DataPathToBeRemoved))
			// TS 29.512 V17.18.0 4.2.4.15: retain the previous active PCC rule when its
			// modification fails, unless the failure also affects that previous rule.
			if sm.PCCRules["rollback-rule"].Precedence != oldPCC.Precedence {
				t.Errorf("PCC rollback missing: expected old precedence %d, got %d",
					oldPCC.Precedence, sm.PCCRules["rollback-rule"].Precedence)
			}
			if sm.PCCRules["rollback-rule"].Datapath != oldPath {
				t.Error("PCC rollback missing: active rule no longer points to its previously installed data path")
			}
			// Session-rule retention is also described in TS 29.512 V17.18.0 4.2.4.21;
			// its error-report procedure depends on SessionRuleErrorHandling support.
			if sm.SessionRules[ueQosModTestRule].Pcf_SMPolCtrl_SessionRule != oldSession {
				t.Error("session policy rollback missing: the failed request's new session rule remains selected")
			}
			require.Equal(t, smf_context.Active, sm.State())
			require.Equal(t, oldPaths, sm.Tunnel.DataPathPool)
			require.Equal(t, oldPDRs, sm.PFCPContext[ueQosModTestUPF].PDRs)
			require.Equal(t, oldCharging, sm.ChargingInfo)
			require.Empty(t, sm.DataPathToBeRemoved)
			for id, entry := range sm.UrrTable[oldPath.FirstDPNode.UPF.UUID()] {
				require.Equal(t, oldUrrPDRs[id], entry.PDRIDs)
				require.Equal(t, len(oldUrrPDRs[id]), entry.RefCount)
			}
			for _, pdr := range oldPDRs {
				require.Equal(t, smf_context.RULE_CREATE, pdr.State)
				require.Equal(t, smf_context.RULE_CREATE, pdr.FAR.State)
			}
			upf := oldPath.FirstDPNode.UPF
			require.NotEmpty(t, reserved)
			for qer := range reserved {
				require.Nil(t, upf.GetQERById(qer.QERID), "a confirmed rejection allows releasing the abandoned allocation")
			}
			client.onRequest = nil
			client.cause = ie.CauseRequestAccepted
			retry := httptest.NewRecorder()
			retryContext, _ := gin.CreateTestContext(retry)
			retryContext.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/update", nil)
			p.HandleSMPolicyUpdateNotify(retryContext,
				models.Pcf_SMPolCtrl_SmPolicyNotification{SmPolicyDecision: decision}, sm.Ref)
			retryContext.Writer.WriteHeaderNow()
			require.Equal(t, http.StatusNoContent, retry.Code, retry.Body.String())
			require.Empty(t, sm.DataPathToBeRemoved)
			require.Len(t, sm.Tunnel.DataPathPool, len(oldPaths))
			require.Len(t, sm.PFCPContext[ueQosModTestUPF].PDRs, len(oldPDRs))
			require.Equal(t, "2000 Kbps", sm.SelectedSessionRule().AuthSessAmbr.Uplink)
			require.NotSame(t, oldPath, sm.PCCRules["rollback-rule"].Datapath)
		})
	}
}

func TestSMPolicyUpdateNotifyRestoresInvalidSessionDecision(t *testing.T) {
	e := newReleasedTestEnv(t)
	original := smf_context.NewSessionRule(&models.Pcf_SMPolCtrl_SessionRule{SessRuleId: "session"})
	e.sm.SessionRules["session"] = original
	e.sm.SelectedSessionRuleID = "session"
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/update", nil)
	e.p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{
		SmPolicyDecision: &models.Pcf_SMPolCtrl_SmPolicyDecision{
			SessRules: map[string]*models.Pcf_SMPolCtrl_SessionRule{"session": nil},
		},
	}, e.sm.Ref)
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Same(t, original, e.sm.SelectedSessionRule())
	require.Equal(t, smf_context.Active, e.sm.State())
}
