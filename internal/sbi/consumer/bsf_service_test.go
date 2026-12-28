//nolint:testpackage // Package-local access is required to verify the BSF HTTP client policy.
package consumer

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/app"
	"github.com/free5gc/smf/pkg/factory"
)

func TestSBIBsfTLSVerification(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	for _, verify := range []bool{false, true} {
		cfg := &factory.Config{Configuration: &factory.Configuration{Sbi: &factory.Sbi{Tls: &factory.Tls{Verify: verify}}}}
		mockApp := app.NewMockApp(gomock.NewController(t))
		mockApp.EXPECT().Config().Return(cfg).AnyTimes()
		service := &nbsfService{consumer: &Consumer{App: mockApp}}
		client := service.getHTTPClient()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if resp != nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Errorf("close response body: %v", closeErr)
			}
		}
		if verify {
			var unknown x509.UnknownAuthorityError
			if !errors.As(err, &unknown) {
				t.Fatalf("expected certificate rejection, got %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

// A BSF that accepts the connection but never answers must not hold up the PDU session establishment: the SMF
// selects the PCF through the NRF instead.
func TestPCFSelectionWithSilentBSF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		consumer := newNrfTestConsumer(t)
		for nfType, serviceName := range map[string]string{"BSF": "nbsf-management", "PCF": "npcf-smpolicycontrol"} {
			gock.New(testNrfUri).
				Get("/nnrf-disc/v1/nf-instances").
				MatchParam("target-nf-type", nfType).
				Reply(http.StatusOK).
				JSON(map[string]any{"nfInstances": []any{map[string]any{
					"nfInstanceId": testNfId, "nfType": nfType, "nfStatus": "REGISTERED",
					"nfServices": []any{map[string]any{
						"serviceInstanceId": "0", "serviceName": serviceName, "scheme": "http",
						"nfServiceStatus": "REGISTERED",
						"ipEndPoints":     []any{map[string]any{"ipv4Address": "127.0.0.1", "port": 8000}},
					}},
				}}})
		}
		transport, ok := consumer.nbsfService.getHTTPClient().Transport.(*http.Transport)
		require.True(t, ok)
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			conn, _ := net.Pipe() // nobody at the other end
			return conn, nil
		}
		smContext := &smf_context.SMContext{Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{
			Supi: "imsi-208930000000001", Dnn: "internet",
		}}

		start := time.Now()
		require.NoError(t, consumer.BSFAwarePCFSelection(smContext))
		require.Equal(t, bsfRequestTimeout, time.Since(start))
		require.Equal(t, models.Nrf_NFMgmt_NFType_PCF, smContext.SelectedPCFProfile.NfType)
	})
}

// All callers share one client, also when the first ones arrive together.
func TestBSFClientIsShared(t *testing.T) {
	mockApp := app.NewMockApp(gomock.NewController(t))
	mockApp.EXPECT().Config().DoAndReturn(func() *factory.Config {
		time.Sleep(20 * time.Millisecond) // keep the first caller busy until the others arrive
		return &factory.Config{Configuration: &factory.Configuration{Sbi: &factory.Sbi{Tls: &factory.Tls{}}}}
	}).AnyTimes()
	service := &nbsfService{consumer: &Consumer{App: mockApp}}
	clients := make([]*http.Client, 16)
	var wg sync.WaitGroup
	for i := range clients {
		wg.Go(func() { clients[i] = service.getHTTPClient() })
	}
	wg.Wait()
	for _, client := range clients {
		require.Same(t, clients[0], client)
	}
}
