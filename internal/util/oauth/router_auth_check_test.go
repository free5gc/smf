package util_oauth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"

	"github.com/free5gc/openapi/models"
	"github.com/free5gc/openapi/testutil"
	"github.com/free5gc/smf/internal/util/oauth"
)

const (
	Valid   = "valid"
	Invalid = "invalid"
)

type mockSMFContext struct{}

func newMockSMFContext() *mockSMFContext {
	return &mockSMFContext{}
}

func (m *mockSMFContext) AuthorizationCheck(token string, serviceName models.Nrf_NFMgmt_ServiceName) error {
	if token == Valid {
		return nil
	}

	return errors.New("invalid token")
}

func TestRouterAuthorizationCheck_Check(t *testing.T) {
	fixture := testutil.NewTLS(t)
	fixture.Configure(t, "https://nrf.example")
	// Mock gin.Context
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	var err error
	c.Request, err = http.NewRequestWithContext(context.Background(), "GET", "/", nil)
	if err != nil {
		t.Errorf("error on http request: %+v", err)
	}

	type Args struct {
		token string
	}
	type Want struct {
		statusCode int
	}

	tests := []struct {
		name string
		args Args
		want Want
	}{
		{
			name: "Valid Token",
			args: Args{
				token: Valid,
			},
			want: Want{
				statusCode: http.StatusOK,
			},
		},
		{
			name: "Invalid Token",
			args: Args{
				token: Invalid,
			},
			want: Want{
				statusCode: http.StatusUnauthorized,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w = httptest.NewRecorder()
			c, _ = gin.CreateTestContext(w)
			c.Request, err = http.NewRequestWithContext(context.Background(), "GET", "/", nil)
			if err != nil {
				t.Errorf("error on http request: %+v", err)
			}
			c.Request.Header.Set("Authorization", tt.args.token)

			rac := util_oauth.NewRouterAuthorizationCheck(models.Nrf_NFMgmt_ServiceName("testService"))
			c.Request.TLS = fixture.ConnectionState()
			rac.Check(c, newMockSMFContext())
			if w.Code != tt.want.statusCode {
				t.Errorf("StatusCode should be %d, but got %d", tt.want.statusCode, w.Code)
			}
		})
	}
}

func (m *mockSMFContext) OAuth2Enabled() bool { return true }

func TestOAuthRejectsMissingTLS(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	c.Request.Header.Set("Authorization", Valid)
	rac := util_oauth.NewRouterAuthorizationCheck(models.Nrf_NFMgmt_ServiceName("testService"))
	rac.Check(c, newMockSMFContext())
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("request without TLS reached protected route: %d", w.Code)
	}
}
