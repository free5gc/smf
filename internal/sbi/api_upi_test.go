//nolint:testpackage // HTTP contract tests exercise the UPI route handlers directly.
package sbi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/factory"
)

func TestPostUpNodesLinksRejectsNilEntries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	applyRoutes(router.Group(factory.UpiUriPrefix), (&Server{}).getUPIRoutes())

	testCases := []struct {
		name string
		body string
	}{
		{
			name: "nil upNodes entry",
			body: `{"upNodes":{"UPF":null},"links":[]}`,
		},
		{
			name: "sNssaiUpfInfos entry missing sNssai",
			body: `{"upNodes":{"UPF":{"type":"UPF","nodeID":"127.0.0.99",` +
				`"sNssaiUpfInfos":[{"dnnUpfInfoList":[]}]}},"links":[]}`,
		},
		{
			name: "nil sNssaiUpfInfos entry",
			body: `{"upNodes":{"UPF":{"type":"UPF","nodeID":"127.0.0.99","sNssaiUpfInfos":[null]}},"links":[]}`,
		},
		{
			name: "nil dnnUpfInfoList entry",
			body: `{"upNodes":{"UPF":{"type":"UPF","nodeID":"127.0.0.99",` +
				`"sNssaiUpfInfos":[{"sNssai":{"sst":1},"dnnUpfInfoList":[null]}]}},` +
				`"links":[]}`,
		},
		{
			name: "nil interfaces entry",
			body: `{"upNodes":{"UPF":{"type":"UPF","nodeID":"127.0.0.99","interfaces":[null]}},"links":[]}`,
		},
		{
			name: "nil pools entry",
			body: `{"upNodes":{"UPF":{"type":"UPF","nodeID":"127.0.0.99",` +
				`"sNssaiUpfInfos":[{"sNssai":{"sst":1},"dnnUpfInfoList":` +
				`[{"dnn":"internet","pools":[null]}]}]}},"links":[]}`,
		},
		{
			name: "nil links entry",
			body: `{"upNodes":{},"links":[null]}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			upi, err := smf_context.NewUserPlaneInformation(&factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{},
				Links:   []*factory.UPLink{},
			})
			require.NoError(t, err)
			oldUPI := smf_context.GetSelf().UserPlaneInformation
			smf_context.GetSelf().UserPlaneInformation = upi
			t.Cleanup(func() {
				smf_context.GetSelf().UserPlaneInformation = oldUPI
			})

			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
				factory.UpiUriPrefix+"/upNodesLinks", bytes.NewBufferString(tc.body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()

			require.NotPanics(t, func() {
				router.ServeHTTP(response, request)
			})
			require.Equal(t, http.StatusBadRequest, response.Code)
			require.Contains(t, response.Body.String(), `"error"`)
		})
	}
}
