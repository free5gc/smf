package processor

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

// Encode the two forms separately. go-pfcp's constructor sets AURI for any
// nonzero value, which makes the low 15 bits irrelevant (TS 29.244 8.2.91).
func additionalReports(value uint16) *ie.IE {
	return ie.New(ie.AdditionalUsageReportsInformation, []byte{byte(value >> 8), byte(value)})
}

func finalUsage(id uint32) *ie.IE {
	return ie.NewUsageReportWithinSessionReportRequest(ie.NewURRID(id), ie.NewURSEQN(0),
		ie.NewUsageReportTrigger(0, 0x08), ie.NewVolumeMeasurement(7, 42, 42, 0, 0, 0, 0))
}

func TestDeletionAdditionalReports(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause uint8
		info  *ie.IE
		last  *ie.IE
	}{
		{"accepted with AURI", ie.CauseRequestAccepted, ie.NewAdditionalUsageReportsInformation(1), ie.NewPFCPSRReqFlags(1)},
		{"total in response", 2, additionalReports(3), nil},
		{"total in report", 2, additionalReports(0x8000), additionalReports(3)},
		{"last report", 2, additionalReports(5), ie.NewPFCPSRReqFlags(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm := chargingReleaseOrderSession(t)
			sm.UrrReports = nil
			node, upf := newSourceTestUPF(t, "192.0.2.152")
			upf.EstablishAssociation(context.Background())
			t.Cleanup(upf.CancelAssociation)
			sm.AllocateLocalSEIDForUPPath(smf_context.UPPath{{NodeID: node, UPF: upf}})
			session := sm.PFCPContext[node.String()]
			session.RemoteSEID = 201
			local := session.LocalSEID
			p.SetActivePFCPClient(&fakeActivePFCPClient{
				deleteCtx: func(
					context.Context, *message.SessionDeletionRequest, *net.UDPAddr, uint64,
				) (*message.SessionDeletionResponse, error) {
					return message.NewSessionDeletionResponse(0, 0, local, 1, 0, ie.NewCause(tc.cause), tc.info,
						ie.NewUsageReportWithinSessionDeletionResponse(ie.NewURRID(1), ie.NewURSEQN(0),
							ie.NewUsageReportTrigger(0, 0x08), ie.NewVolumeMeasurement(7, 20, 20, 0, 0, 0, 0))), nil
				},
			})
			synctest.Test(t, func(t *testing.T) {
				// The SBI release procedure owns SMLock while waiting for PFCP.
				sm.SMLock.Lock()
				defer sm.SMLock.Unlock()
				results := make(chan SendPfcpResult, 1)
				go p.deletePfcpSession(upf, sm, results)
				synctest.Wait()
				require.Empty(t, results, "completed before the first additional report")
				require.EqualValues(t, 201, session.RemoteSEID)
				require.Same(t, sm, smf_context.GetSMContextBySEID(local))
				report := func(seq uint32, ies ...*ie.IE) {
					t.Helper()
					ies = append(ies, ie.NewReportType(0, 0, 1, 0))
					req := message.NewSessionReportRequest(0, 0, local, seq, 0, ies...)
					cause, seid := p.HandleSessionReportRequest(req, upf.PFCPAddr())
					require.Equal(t, ie.CauseRequestAccepted, cause)
					require.EqualValues(t, 201, seid)
				}
				report(10, finalUsage(2), finalUsage(3))
				synctest.Wait()
				require.Empty(t, results, "inline reports and AURI's spare count must not end the wait")
				if tc.last == nil {
					report(11, finalUsage(4))
				} else {
					report(11, finalUsage(4), tc.last)
				}
				synctest.Wait()
				require.Len(t, results, 1)
				require.Equal(t, SendPfcpResult{Status: smf_context.SessionReleaseSuccess}, <-results)
				require.Zero(t, session.RemoteSEID)
				require.Len(t, sm.UrrReports, 4)
				_, registered := p.deletionReports.Load(local)
				require.False(t, registered)
			})
		})
	}
}

func TestDeletionAdditionalReportsTimeout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause uint8
		info  *ie.IE
	}{
		{"unknown total", 2, additionalReports(0x8000)},
		{"unacknowledged", 1, ie.New(318, []byte{1})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm := chargingReleaseOrderSession(t)
			sm.UrrReports = nil
			node, upf := newSourceTestUPF(t, "192.0.2.153")
			upf.EstablishAssociation(context.Background())
			t.Cleanup(upf.CancelAssociation)
			sm.AllocateLocalSEIDForUPPath(smf_context.UPPath{{NodeID: node, UPF: upf}})
			session := sm.PFCPContext[node.String()]
			session.RemoteSEID = 201
			session.RemoteIPv4 = net.ParseIP("198.51.100.1")
			local := session.LocalSEID
			p.SetActivePFCPClient(&fakeActivePFCPClient{deleteCtx: func(
				context.Context, *message.SessionDeletionRequest, *net.UDPAddr, uint64,
			) (*message.SessionDeletionResponse, error) {
				return message.NewSessionDeletionResponse(0, 0, local, 1, 0, ie.NewCause(tc.cause), tc.info), nil
			}})
			synctest.Test(t, func(t *testing.T) {
				results := make(chan SendPfcpResult, 1)
				go p.deletePfcpSession(upf, sm, results)
				synctest.Wait()
				req := message.NewSessionReportRequest(0, 0, local, 2, 0,
					ie.NewReportType(0, 0, 1, 0), finalUsage(1), ie.NewPFCPSRReqFlags(1))
				cause, _ := p.HandleSessionReportRequest(req, &net.UDPAddr{IP: net.ParseIP("192.0.2.77")})
				require.Equal(t, ie.CauseSessionContextNotFound, cause)
				req.UsageReport = append(req.UsageReport, ie.NewUsageReportWithinSessionReportRequest(ie.NewURRID(2)))
				cause, _ = p.HandleSessionReportRequest(req, upf.PFCPAddr())
				require.Equal(t, ie.CauseMandatoryIEIncorrect, cause)
				require.Empty(t, sm.UrrReports)
				time.Sleep(deletionReportWait - time.Millisecond)
				require.Empty(t, results)
				partial := message.NewSessionReportRequest(0, 0, local, 3, 0, ie.NewReportType(0, 0, 1, 0), finalUsage(1))
				cause, _ = p.HandleSessionReportRequest(partial, &net.UDPAddr{IP: session.RemoteIPv4})
				require.Equal(t, ie.CauseRequestAccepted, cause)
				time.Sleep(time.Millisecond)
				synctest.Wait()
				require.Len(t, results, 1, "partial reports must not restart the deadline")
				require.Equal(t, smf_context.SessionReleaseSuccess, (<-results).Status)
				require.Zero(t, session.RemoteSEID)
				require.Nil(t, session.RemoteIPv4)
				cause, _ = p.HandleSessionReportRequest(partial, upf.PFCPAddr())
				require.Equal(t, ie.CauseSessionContextNotFound, cause)
				require.Len(t, sm.UrrReports, 1)
			})
		})
	}
}

func TestDeletionAdditionalReportsBeforeCHFRelease(t *testing.T) {
	p, sm := chargingReleaseOrderSession(t)
	prepareReleaseResponseTest(t, p, sm)
	upf := sm.Tunnel.DataPathPool[1].FirstDPNode.UPF
	delete(sm.PFCPContext, upf.NodeID.String())
	sm.AllocateLocalSEIDForUPPath(smf_context.UPPath{{NodeID: upf.NodeID, UPF: upf}})
	session := sm.PFCPContext[upf.NodeID.String()]
	session.RemoteSEID = 200
	local := session.LocalSEID
	sm.UrrReports = nil
	sm.ChargingInfo[1].UpfId = upf.UUID()
	requests := make(chan models.Chf_ConvCharging_ChargingDataRequest, 2)
	server := chargingReleaseOrderServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/release") {
			t.Errorf("unexpected charging request %s", r.URL.Path)
		}
		var request models.Chf_ConvCharging_ChargingDataRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode charging release: %v", err)
		}
		requests <- request
		w.WriteHeader(http.StatusNoContent)
	})
	sm.SelectedCHFProfile = chargingReleaseOrderProfile(models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING, server.URL)
	started := make(chan struct{})
	p.SetActivePFCPClient(&fakeActivePFCPClient{deleteCtx: func(
		context.Context, *message.SessionDeletionRequest, *net.UDPAddr, uint64,
	) (*message.SessionDeletionResponse, error) {
		close(started)
		return message.NewSessionDeletionResponse(0, 0, local, 1, 0, ie.NewCause(2), additionalReports(1)), nil
	}})
	status := make(chan int, 1)
	go func() { status <- releaseResponseRequest(t, p, sm, chargingAMFRelease).Code }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no PFCP deletion request")
	}
	require.Same(t, sm, smf_context.GetSMContextBySEID(local))
	require.False(t, sm.ChargingReleaseRequested())
	req := message.NewSessionReportRequest(0, 0, local, 2, 0, ie.NewReportType(0, 0, 1, 0), finalUsage(1))
	cause, seid := p.HandleSessionReportRequest(req, upf.PFCPAddr())
	require.Equal(t, ie.CauseRequestAccepted, cause)
	require.EqualValues(t, 200, seid)
	select {
	case code := <-status:
		require.Equal(t, http.StatusNoContent, code)
	case <-time.After(time.Second):
		t.Fatal("release did not complete after the last report")
	}
	retryChargingNow(p)
	require.Len(t, requests, 1)
	request := <-requests
	require.Len(t, request.MultipleUnitUsage, 1)
	usage := request.MultipleUnitUsage[0]
	require.Len(t, usage.UsedUnitContainer, 1)
	require.EqualValues(t, 42, usage.UsedUnitContainer[0].TotalVolume)
	require.Nil(t, usage.RequestedUnit)
	require.Eventually(t, func() bool { return smf_context.GetSMContextBySEID(local) == nil },
		time.Second, time.Millisecond)
}
