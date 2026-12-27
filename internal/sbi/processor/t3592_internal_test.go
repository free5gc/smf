package processor

import (
	"net/http"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/nas/message"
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
