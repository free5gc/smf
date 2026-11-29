package processor

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/sbi/consumer"
	"github.com/free5gc/smf/pkg/app"
	"github.com/free5gc/smf/pkg/factory"
)

type aniReportApp struct {
	app.App
	consumer *consumer.Consumer
}

func (a *aniReportApp) Consumer() *consumer.Consumer { return a.consumer }

// TS 29.512 clause 4.2.4.9: requested access network information is reported asynchronously.
func TestReportAccessNetworkInfo(t *testing.T) {
	const pcfURL = "http://127.0.0.7:8000"
	smfApp := &aniReportApp{}
	c, err := consumer.NewConsumer(smfApp)
	require.NoError(t, err)
	smfApp.consumer = c
	p, err := NewProcessor(smfApp)
	require.NoError(t, err)

	openapi.InterceptInnerHttp2Client(t, false)
	// Mocks left by other tests in this package could answer first: gock matches in registration order.
	gock.Flush()
	t.Cleanup(gock.Off)
	// The report is sent in the background and completes after the test has seen it: let it finish
	// before HTTP interception is removed.
	t.Cleanup(func() { time.Sleep(50 * time.Millisecond) })
	reports := make(chan models.Pcf_SMPolCtrl_SmPolicyUpdateContextData, 1)
	gock.New(pcfURL + factory.PcfSmpolicycontrolUriPrefix).Post("/sm-policies/imsi-208930000001241-10/update").
		AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
			raw, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return false, errRead
			}
			var report models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
			if errJSON := json.Unmarshal(raw, &report); errJSON != nil {
				return false, errJSON
			}
			reports <- report
			return true, nil
		}).Reply(http.StatusOK).JSON(models.Pcf_SMPolCtrl_SmPolicyDecision{})

	ueLocation := &models.UserLocation{NrLocation: &models.NrLocation{
		Tai: &models.Tai{PlmnId: &models.PlmnId{Mcc: "208", Mnc: "93"}, Tac: "000001"},
	}}
	smContext := &smf_context.SMContext{
		Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{
			UeLocation: ueLocation,
			UeTimeZone: "+08:00",
		},
		SMPolicyID: "imsi-208930000001241-10",
		SelectedPCFProfile: models.Nrf_NFDisc_NFProfile{
			NfServices: []models.Nrf_NFDisc_NFService{{
				ServiceName:     models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL,
				NfServiceStatus: models.Nrf_NFMgmt_NFServiceStatus_REGISTERED,
				Scheme:          models.UriScheme_HTTP,
				IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{{
					Ipv4Address: "127.0.0.7",
					Transport:   models.Nrf_NFMgmt_TransportProtocol_TCP,
					Port:        8000,
				}},
			}},
		},
	}
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO,
		},
		LastReqRuleData: []models.Pcf_SMPolCtrl_RequestedRuleData{{
			RefPccRuleIds: []string{"PccRuleId-1"},
			ReqData: []models.Pcf_SMPolCtrl_RequestedRuleDataType{
				models.Pcf_SMPolCtrl_RequestedRuleDataType_USER_LOC_INFO,
			},
		}},
	}
	smContext.RecordSmPolicyDecision(&models.Pcf_SMPolCtrl_SmPolicyDecision{SuppFeat: smf_context.SmPolicySuppFeat})
	smContext.RecordSmPolicyDecision(decision)

	p.reportAccessNetworkInfo(smContext, decision)

	select {
	case report := <-reports:
		require.Equal(t, models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{
			RepPolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
				models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO,
			},
			UserLocationInfo: ueLocation,
		}, report)
	case <-time.After(time.Second):
		t.Fatal("expected an access network information report to the PCF")
	}
}

// TS 29.512 clause 4.2.4.9: the time zone the SMF does not have is requested from the AMF before
// the report.
func TestReportAccessNetworkInfoFromAmf(t *testing.T) {
	const pcfURL = "http://127.0.0.7:8000"
	smfApp := &aniReportApp{}
	c, err := consumer.NewConsumer(smfApp)
	require.NoError(t, err)
	smfApp.consumer = c
	p, err := NewProcessor(smfApp)
	require.NoError(t, err)

	openapi.InterceptInnerHttp2Client(t, false)
	gock.Flush()
	t.Cleanup(gock.Off)
	// The report is sent in the background and completes after the test has seen it: let it finish
	// before HTTP interception is removed.
	t.Cleanup(func() { time.Sleep(50 * time.Millisecond) })
	gock.New("http://127.0.0.18:8000/namf-evts/v1").Post("/subscriptions").Reply(http.StatusCreated).
		JSON(models.Amf_EvtExpos_AmfCreatedEventSubscription{
			SubscriptionId: "1",
			ReportList: []models.Amf_EvtExpos_AmfEventReport{
				{Type: models.Amf_EvtExpos_AmfEventType_TIMEZONE_REPORT, Timezone: "+08:00"},
			},
		})
	reports := make(chan models.Pcf_SMPolCtrl_SmPolicyUpdateContextData, 1)
	gock.New(pcfURL + factory.PcfSmpolicycontrolUriPrefix).Post("/sm-policies/imsi-208930000001241-10/update").
		AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
			raw, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return false, errRead
			}
			var report models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
			if errJSON := json.Unmarshal(raw, &report); errJSON != nil {
				return false, errJSON
			}
			reports <- report
			return true, nil
		}).Reply(http.StatusOK).JSON(models.Pcf_SMPolCtrl_SmPolicyDecision{})

	endpoint := func(service models.Nrf_NFMgmt_ServiceName, ip string) models.Nrf_NFDisc_NFService {
		return models.Nrf_NFDisc_NFService{
			ServiceName:     service,
			NfServiceStatus: models.Nrf_NFMgmt_NFServiceStatus_REGISTERED,
			Scheme:          models.UriScheme_HTTP,
			IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{{
				Ipv4Address: ip, Transport: models.Nrf_NFMgmt_TransportProtocol_TCP, Port: 8000,
			}},
		}
	}
	smContext := &smf_context.SMContext{
		Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{
			Supi: "imsi-208930000001241",
		},
		SMPolicyID: "imsi-208930000001241-10",
		SelectedPCFProfile: models.Nrf_NFDisc_NFProfile{NfServices: []models.Nrf_NFDisc_NFService{
			endpoint(models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL, "127.0.0.7"),
		}},
		AMFProfile: models.Nrf_NFDisc_NFProfile{NfServices: []models.Nrf_NFDisc_NFService{
			endpoint(models.Nrf_NFMgmt_ServiceName_NAMF_EVTS, "127.0.0.18"),
		}},
	}
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO,
		},
		LastReqRuleData: []models.Pcf_SMPolCtrl_RequestedRuleData{{
			RefPccRuleIds: []string{"PccRuleId-1"},
			ReqData: []models.Pcf_SMPolCtrl_RequestedRuleDataType{
				models.Pcf_SMPolCtrl_RequestedRuleDataType_MS_TIME_ZONE,
			},
		}},
	}
	smContext.RecordSmPolicyDecision(&models.Pcf_SMPolCtrl_SmPolicyDecision{SuppFeat: smf_context.SmPolicySuppFeat})
	smContext.RecordSmPolicyDecision(decision)

	p.reportAccessNetworkInfo(smContext, decision)

	select {
	case report := <-reports:
		require.Equal(t, models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{
			RepPolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
				models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO,
			},
			UeTimeZone: "+08:00",
		}, report)
	case <-time.After(time.Second):
		t.Fatal("expected an access network information report to the PCF")
	}
}

// TS 29.512 clause 4.2.4.9: the information the AMF cannot provide in its response to the one-time
// subscription is notified later, and the report waits for it.
func TestReportAccessNetworkInfoNotifiedLaterByAmf(t *testing.T) {
	const pcfURL = "http://127.0.0.7:8000"
	smfApp := &aniReportApp{}
	c, err := consumer.NewConsumer(smfApp)
	require.NoError(t, err)
	smfApp.consumer = c
	p, err := NewProcessor(smfApp)
	require.NoError(t, err)

	openapi.InterceptInnerHttp2Client(t, false)
	gock.Flush()
	t.Cleanup(gock.Off)
	t.Cleanup(func() { time.Sleep(50 * time.Millisecond) })
	// The AMF cannot provide the time zone immediately.
	gock.New("http://127.0.0.18:8000/namf-evts/v1").Post("/subscriptions").Reply(http.StatusCreated).
		JSON(models.Amf_EvtExpos_AmfCreatedEventSubscription{SubscriptionId: "1"})
	reports := make(chan models.Pcf_SMPolCtrl_SmPolicyUpdateContextData, 2)
	gock.New(pcfURL + factory.PcfSmpolicycontrolUriPrefix).Post("/sm-policies/imsi-208930000001241-10/update").
		Persist().
		AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
			raw, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return false, errRead
			}
			var report models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
			if errJSON := json.Unmarshal(raw, &report); errJSON != nil {
				return false, errJSON
			}
			reports <- report
			return true, nil
		}).Reply(http.StatusOK).JSON(models.Pcf_SMPolCtrl_SmPolicyDecision{})

	endpoint := func(service models.Nrf_NFMgmt_ServiceName, ip string) models.Nrf_NFDisc_NFService {
		return models.Nrf_NFDisc_NFService{
			ServiceName:     service,
			NfServiceStatus: models.Nrf_NFMgmt_NFServiceStatus_REGISTERED,
			Scheme:          models.UriScheme_HTTP,
			IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{{
				Ipv4Address: ip, Transport: models.Nrf_NFMgmt_TransportProtocol_TCP, Port: 8000,
			}},
		}
	}
	smContext := &smf_context.SMContext{
		Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{
			Supi: "imsi-208930000001241",
		},
		SMPolicyID: "imsi-208930000001241-10",
		SelectedPCFProfile: models.Nrf_NFDisc_NFProfile{NfServices: []models.Nrf_NFDisc_NFService{
			endpoint(models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL, "127.0.0.7"),
		}},
		AMFProfile: models.Nrf_NFDisc_NFProfile{NfServices: []models.Nrf_NFDisc_NFService{
			endpoint(models.Nrf_NFMgmt_ServiceName_NAMF_EVTS, "127.0.0.18"),
		}},
	}
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO,
		},
		LastReqRuleData: []models.Pcf_SMPolCtrl_RequestedRuleData{{
			RefPccRuleIds: []string{"PccRuleId-1"},
			ReqData: []models.Pcf_SMPolCtrl_RequestedRuleDataType{
				models.Pcf_SMPolCtrl_RequestedRuleDataType_MS_TIME_ZONE,
			},
		}},
	}
	smContext.SMLock.Lock()
	smContext.RecordSmPolicyDecision(&models.Pcf_SMPolCtrl_SmPolicyDecision{SuppFeat: smf_context.SmPolicySuppFeat})
	smContext.RecordSmPolicyDecision(decision)
	p.reportAccessNetworkInfo(smContext, decision)
	smContext.SMLock.Unlock()

	select {
	case report := <-reports:
		t.Fatalf("reported before the AMF provides the time zone: %+v", report)
	case <-time.After(200 * time.Millisecond):
	}

	// The AMF notifies the time zone (HandleAmfEventNotification, once the SM context is found).
	ueLocation, ueTimeZone := smf_context.AccessNetworkInfoFromAmfReports([]models.Amf_EvtExpos_AmfEventReport{
		{Type: models.Amf_EvtExpos_AmfEventType_TIMEZONE_REPORT, Timezone: "+08:00"},
	})
	p.completeAccessNetworkInfo(smContext, ueLocation, ueTimeZone)

	select {
	case report := <-reports:
		require.Equal(t, models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{
			RepPolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
				models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO,
			},
			UeTimeZone: "+08:00",
		}, report)
	case <-time.After(time.Second):
		t.Fatal("expected an access network information report to the PCF")
	}

	// The time zone is kept in the SM context; a notification for an unknown SM context is
	// rejected, and nothing is reported again.
	smContext.SMLock.Lock()
	require.Equal(t, "+08:00", smContext.UeTimeZone)
	smContext.SMLock.Unlock()
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	p.HandleAmfEventNotification(ginCtx, "urn:uuid:unknown", models.Amf_EvtExpos_AmfEventNotification{})
	require.Equal(t, http.StatusNotFound, ginCtx.Writer.Status())
	select {
	case report := <-reports:
		t.Fatalf("reported again: %+v", report)
	case <-time.After(100 * time.Millisecond):
	}
}
