package processor

import (
	"context"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	pfcp "github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/nas/message"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/sbi/consumer"
	"github.com/free5gc/smf/pkg/factory"
)

// A T3592 retransmission whose N1N2MessageTransfer fails (AMF 404/409,
// timeout, unreachable AMF) must release SMLock; otherwise every later
// UpdateSMContext for the session (the Release Complete included) blocks.
func TestT3592RetransmissionFailureReleasesSMLock(t *testing.T) {
	require.NoError(t, smf_context.InitSmfContext(&factory.Config{
		Info:          &factory.Info{Description: "T3592 retransmission regression"},
		Configuration: &factory.Configuration{Sbi: &factory.Sbi{}},
	}))
	self := smf_context.GetSelf()
	oldOAuth2Required, oldConfig := self.OAuth2Required, factory.SmfConfig
	self.OAuth2Required = false
	factory.SmfConfig = &factory.Config{Configuration: &factory.Configuration{
		T3592: &factory.TimerValue{Enable: true, ExpireTime: 10 * time.Millisecond, MaxRetryTimes: 1000},
	}}
	t.Cleanup(func() {
		self.OAuth2Required, factory.SmfConfig = oldOAuth2Required, oldConfig
	})

	smContext := smf_context.NewSMContext("imsi-208930000000258", 5)
	t.Cleanup(func() { smf_context.RemoveSMContext(smContext.Ref) })
	smContext.Smf_PDUSess_SmContextCreateData = &models.Smf_PDUSess_SmContextCreateData{
		Supi: "imsi-208930000000258", PduSessionId: 5,
	}
	// An empty Namf_Communication API prefix makes every N1N2MessageTransfer
	// fail before any request is sent.
	smContext.CommunicationClientApiPrefix = ""

	p := newEventExposureProcessor(t)
	smContext.SMLock.Lock()
	p.sendGSMPDUSessionReleaseCommand(smContext, []byte{0x2e, 0x05, 0x02, 0xd3, 0x24})
	timer := smContext.T3592
	smContext.SMLock.Unlock()
	require.NotNil(t, timer)
	t.Cleanup(timer.Stop)

	require.Eventually(t, func() bool { return timer.ExpireTimes() >= 2 }, 2*time.Second, time.Millisecond,
		"T3592 did not expire twice")
	require.Eventually(t, smContext.SMLock.TryLock, time.Second, time.Millisecond,
		"SMLock is still held after a failed T3592 retransmission")
	smContext.SMLock.Unlock()
}

// TS 24.501 6.3.3.5 c): a Release Request for the same session must
// leave the outstanding Release Command and its retry budget intact.
func TestT3592ReleaseRequestCollision(t *testing.T) {
	p, sm := chargingReleaseOrderSession(t)
	deletions := prepareReleaseResponseTest(t, p, sm)
	factory.SmfConfig.Configuration.T3592 = &factory.TimerValue{
		Enable: true, ExpireTime: 16 * time.Second, MaxRetryTimes: 4,
	}
	t.Cleanup(sm.StopT3592)

	first := releaseResponseRequest(t, p, sm, chargingUERelease)
	require.Equal(t, http.StatusOK, first.Code)
	require.Equal(t, smf_context.InActivePending, sm.State())
	timer := sm.T3592
	require.NotNil(t, timer)

	for _, pti := range []uint8{1, 2} {
		rec := sendUpdateWithN1(t, p, sm, &message.PDUSessRelReq{PDUSessId: 1, PTI: pti})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Same(t, timer, sm.T3592)
		require.Equal(t, uint8(1), sm.Pti)
		require.Equal(t, int32(1), deletions.Load())
		require.NotContains(t, rec.Body.String(), "n1SmMsg")
		require.NotContains(t, rec.Body.String(), "n2SmInfo")
	}

	rec := sendUpdateWithN1(t, p, sm, &message.PDUSessRelComplete{PDUSessId: 1, PTI: 1})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Nil(t, sm.T3592)
}

// Count attempted AMF calls without making network requests on the fake clock.
type t3592App struct {
	ProcessorSmf
	calls int
}

func (a *t3592App) Consumer() *consumer.Consumer {
	a.calls++
	return a.ProcessorSmf.Consumer()
}

func TestT3592StaleCallbacks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tick    int32
		replace bool
	}{
		{"retry after stop", 1, false},
		{"retry after replacement", 1, true},
		{"expiry after stop", 5, false},
		{"expiry after replacement", 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm := chargingReleaseOrderSession(t)
			app := &t3592App{ProcessorSmf: p.ProcessorSmf}
			p.ProcessorSmf = app
			oldConfig := factory.SmfConfig
			cfg := &factory.TimerValue{Enable: true, ExpireTime: 16 * time.Second, MaxRetryTimes: 4}
			factory.SmfConfig = &factory.Config{Configuration: &factory.Configuration{T3592: cfg}}
			t.Cleanup(func() { factory.SmfConfig = oldConfig })

			synctest.Test(t, func(t *testing.T) {
				nas := []byte{0x2e, 1, 1, 0xd3, 0x24}
				sm.SMLock.Lock()
				p.sendGSMPDUSessionReleaseCommand(sm, nas)
				old := sm.T3592
				sm.SMLock.Unlock()
				time.Sleep(time.Duration(tc.tick-1) * cfg.ExpireTime)
				synctest.Wait()

				// Hold the lock until the timer has selected the first retry or
				// the final expiry. The callback must wait for us to release it.
				sm.SMLock.Lock()
				time.Sleep(cfg.ExpireTime)
				for old.ExpireTimes() < tc.tick {
					runtime.Gosched()
				}
				if tc.replace {
					p.sendGSMPDUSessionReleaseCommand(sm, nas)
				} else {
					sm.StopT3592()
				}
				current := sm.T3592
				sm.SMLock.Unlock()
				synctest.Wait()
				if current != nil {
					defer current.Stop()
				}

				require.Same(t, current, sm.T3592)
				require.Equal(t, int(tc.tick-1), app.calls, "stale callback contacted AMF")
				_, queued := p.chargingReleases.Load(sm.Ref)
				require.False(t, queued)
			})
		})
	}
}

// Recovery finishes N4 deletion before it asks the AMF to send the Release
// Command. A UE request in that gap can complete the pending N1 delivery.
func TestT3592ReleaseRequestDuringPFCPRecovery(t *testing.T) {
	for _, tc := range []struct {
		name         string
		upState      models.Smf_PDUSess_UpCnxState
		transferOK   bool
		timerEnabled bool
	}{
		{"failed transfer with N2", models.Smf_PDUSess_UpCnxState_ACTIVATED, false, true},
		{"failed transfer without N2", models.Smf_PDUSess_UpCnxState_DEACTIVATED, false, false},
		{"initiated transfer without timer", models.Smf_PDUSess_UpCnxState_ACTIVATED, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, sm, state, client := issue1280Env(t, "timeout_applied")
			p := newEventExposureProcessor(t)
			p.SetActivePFCPClient(client)
			sm.Smf_PDUSess_SmContextCreateData = &models.Smf_PDUSess_SmContextCreateData{
				Supi: "imsi-208930000000128", PduSessionId: 10,
			}
			sm.UpCnxState = tc.upState
			sm.SetState(smf_context.Active)
			oldConfig := factory.SmfConfig
			factory.SmfConfig = &factory.Config{Configuration: &factory.Configuration{
				T3592: &factory.TimerValue{Enable: tc.timerEnabled, ExpireTime: 16 * time.Second, MaxRetryTimes: 4},
			}}
			t.Cleanup(func() { factory.SmfConfig = oldConfig })
			t.Cleanup(sm.StopT3592)

			var deletes, transfers atomic.Int32
			client.deleteCtx = func(_ context.Context, req *pfcp.SessionDeletionRequest, _ *net.UDPAddr, seid uint64,
			) (*pfcp.SessionDeletionResponse, error) {
				deletes.Add(1)
				return pfcp.NewSessionDeletionResponse(0, 0, seid, req.Sequence(), 0, ie.NewCause(ie.CauseRequestAccepted)), nil
			}
			amf := chargingReleaseOrderServer(t, func(w http.ResponseWriter, r *http.Request) {
				transfers.Add(1)
				if !tc.transferOK {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if _, err := io.WriteString(w, `{"cause":"N1_N2_TRANSFER_INITIATED"}`); err != nil {
					t.Error(err)
				}
			})
			sm.CommunicationClientApiPrefix = amf.URL
			result := make(chan SendPfcpResult, 1)
			p.modifyExistingPfcpSession(sm, state, result, "")
			require.ErrorIs(t, (<-result).Err, context.DeadlineExceeded)
			retryChargingNow(p)
			require.True(t, sm.PFCPReleaseDone)
			require.Equal(t, smf_context.InActivePending, sm.State())
			require.Nil(t, sm.T3592)
			_, pending := p.pfcpRecoveries.Load(sm)
			require.Equal(t, !tc.transferOK, pending)
			require.Equal(t, tc.transferOK, sm.ReleaseCommandSent)

			rec := sendUpdateWithN1(t, p, sm, &message.PDUSessRelReq{PDUSessId: 10, PTI: 7})
			require.Equal(t, http.StatusOK, rec.Code)
			if tc.transferOK {
				require.NotContains(t, rec.Body.String(), "n1SmMsg")
				require.Zero(t, sm.Pti)
			} else {
				var response models.UpdateSmContextResponse200
				require.NoError(t, openapi.Deserialize(&response, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
				require.NotNil(t, response.BinaryDataN1SmMessage)
				require.NotNil(t, response.JsonData.N1SmMsg)
				require.Equal(t, response.BinaryDataN1SmMessage.ContentID, response.JsonData.N1SmMsg.ContentId)
				cmd, err := message.ParseGSM(response.BinaryDataN1SmMessage.Content)
				require.NoError(t, err)
				require.IsType(t, &message.PDUSessRelCmd{}, cmd)
				require.Equal(t, uint8(7), cmd.ProcedureTransactionID())
				require.Equal(t, tc.upState == models.Smf_PDUSess_UpCnxState_ACTIVATED, response.BinaryDataN2SmInformation != nil)
				require.Equal(t, tc.timerEnabled, sm.T3592 != nil)
			}

			timer := sm.T3592
			require.True(t, sm.ReleaseCommandSent)
			retryChargingNow(p)
			_, pending = p.pfcpRecoveries.Load(sm)
			require.False(t, pending)
			rec = sendUpdateWithN1(t, p, sm, &message.PDUSessRelReq{PDUSessId: 10, PTI: 8})
			require.NotContains(t, rec.Body.String(), "n1SmMsg")
			require.Same(t, timer, sm.T3592)
			require.Equal(t, int32(1), transfers.Load())
			require.Equal(t, int32(1), deletes.Load())
		})
	}
}
