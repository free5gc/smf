package consumer

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/app"
	"github.com/free5gc/smf/pkg/factory"
)

const bsfOAuthTestSupi = "imsi-208930000000001"

type bsfOAuthTestApp struct {
	app.App
	self *smf_context.SMFContext
	cfg  *factory.Config
}

func (a *bsfOAuthTestApp) Context() *smf_context.SMFContext { return a.self }
func (a *bsfOAuthTestApp) Config() *factory.Config          { return a.cfg }

// bsfOAuthRecorder records the token requests the fake NRF received and the
// Authorization header of every query the fake BSF received.
type bsfOAuthRecorder struct {
	mu            sync.Mutex
	tokenRequests []url.Values
	bsfAuth       []string
}

func (r *bsfOAuthRecorder) addToken(form url.Values) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokenRequests = append(r.tokenRequests, form)
}

func (r *bsfOAuthRecorder) addBSF(auth string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bsfAuth = append(r.bsfAuth, auth)
}

func (r *bsfOAuthRecorder) snapshot() ([]url.Values, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]url.Values(nil), r.tokenRequests...), append([]string(nil), r.bsfAuth...)
}

func (r *bsfOAuthRecorder) tokenRequest(scope string) url.Values {
	tokens, _ := r.snapshot()
	for _, form := range tokens {
		if form.Get("scope") == scope {
			return form
		}
	}
	return nil
}

func writeTestBody(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write response: %v", err)
	}
}

// newBSFOAuthNRF starts a fake NRF that issues access tokens (refusing the
// nbsf-management one when refuseBSFToken is set) and discovers one BSF at bsfURL.
func newBSFOAuthNRF(t *testing.T, rec *bsfOAuthRecorder, bsfURL string, refuseBSFToken bool) *httptest.Server {
	t.Helper()
	u, err := url.Parse(bsfURL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	bsfProfile := map[string]any{
		"nfInstanceId":  uuid.NewString(),
		"nfType":        "BSF",
		"nfStatus":      "REGISTERED",
		"ipv4Addresses": []string{host},
		"nfServices": []map[string]any{{
			"serviceInstanceId": "nbsf-management",
			"serviceName":       "nbsf-management",
			"versions":          []map[string]any{{"apiVersionInUri": "v1", "apiFullVersion": "1.0.0"}},
			"scheme":            "http",
			"nfServiceStatus":   "REGISTERED",
			"ipEndPoints":       []map[string]any{{"ipv4Address": host, "port": port}},
		}},
	}

	nrf := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			if parseErr := r.ParseForm(); parseErr != nil {
				t.Errorf("parse token request: %v", parseErr)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rec.addToken(r.PostForm)
			scope := r.PostForm.Get("scope")
			if refuseBSFToken && scope == "nbsf-management" {
				w.WriteHeader(http.StatusBadRequest)
				writeTestBody(t, w, `{"error":"invalid_scope"}`)
				return
			}
			writeTestBody(t, w, `{"access_token":"token-`+scope+`","token_type":"Bearer","expires_in":60}`)
		case http.MethodGet:
			if encodeErr := json.NewEncoder(w).Encode(map[string]any{
				"validityPeriod": 60, "nfInstances": []any{bsfProfile},
			}); encodeErr != nil {
				t.Errorf("encode discovery response: %v", encodeErr)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	nrf.EnableHTTP2 = true
	nrf.StartTLS()
	t.Cleanup(nrf.Close)
	return nrf
}

// TestQueryPCFBindingAccessToken checks that the BSF query carries the
// nbsf-management access token when OAuth2 is required (3GPP TS 33.501
// clause 13.4.1), carries none otherwise, and is not sent without a token.
func TestQueryPCFBindingAccessToken(t *testing.T) {
	cases := []struct {
		name           string
		oauth2         bool
		refuseBSFToken bool
		wantAuth       []string
		wantErr        bool
	}{
		{name: "oauth2 disabled: no token", wantAuth: []string{""}},
		{name: "oauth2 enabled: bearer token", oauth2: true, wantAuth: []string{"Bearer token-nbsf-management"}},
		{name: "token refused: no query", oauth2: true, refuseBSFToken: true, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &bsfOAuthRecorder{}
			bsf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/nbsf-management/v1/pcfBindings" {
					t.Errorf("unexpected BSF path %q", r.URL.Path)
				}
				if q := r.URL.Query(); q.Get("supi") != bsfOAuthTestSupi || q.Get("dnn") != "internet" {
					t.Errorf("unexpected BSF query %q", r.URL.RawQuery)
				}
				rec.addBSF(r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(bsf.Close)
			nrf := newBSFOAuthNRF(t, rec, bsf.URL, tc.refuseBSFToken)

			smfID := uuid.NewString()
			self := &smf_context.SMFContext{
				NfInstanceID: smfID, NrfUri: nrf.URL,
				OAuth2Required: tc.oauth2, NrfNfInstanceID: uuid.NewString(),
			}
			cfg := &factory.Config{Configuration: &factory.Configuration{Sbi: &factory.Sbi{Tls: &factory.Tls{}}}}
			c, err := NewConsumer(&bsfOAuthTestApp{self: self, cfg: cfg})
			require.NoError(t, err)

			smContext := &smf_context.SMContext{
				Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{
					Supi: bsfOAuthTestSupi, Dnn: "internet",
				},
			}
			binding, err := c.nbsfService.QueryPCFBinding(smContext)
			require.Nil(t, binding)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			tokens, auth := rec.snapshot()
			require.Equal(t, tc.wantAuth, auth, "Authorization of the BSF queries")
			if !tc.oauth2 {
				require.Empty(t, tokens, "no token may be requested when OAuth2 is not required")
				return
			}
			form := rec.tokenRequest("nbsf-management")
			require.NotNil(t, form, "an nbsf-management token must be requested")
			require.Equal(t, smfID, form.Get("nfInstanceId"))
			require.Equal(t, "SMF", form.Get("nfType"))
			require.Equal(t, "BSF", form.Get("targetNfType"))
			require.Empty(t, form.Get("targetNfInstanceId"))
		})
	}
}
