package processor

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

// A PFCP Session Report Request with DLDR for a deactivated SM context whose
// default datapath was already removed (e.g. by an SBI PCC rule update) must be
// answered instead of panicking in the NGAP transfer builder.
func TestSessionReportRequestWithDldrAndNoDefaultDatapath(t *testing.T) {
	nodeID, upf := newSourceTestUPF(t, "192.0.2.95")
	upf.EstablishAssociation(context.Background())
	t.Cleanup(upf.CancelAssociation)

	sm := &smf_context.SMContext{
		PDUSessionID: 1,
		UpCnxState:   models.Smf_PDUSess_UpCnxState_DEACTIVATED,
		PFCPContext:  map[string]*smf_context.PFCPSessionContext{},
		Tunnel:       &smf_context.UPTunnel{DataPathPool: smf_context.DataPathPool{}},
	}
	sm.AllocateLocalSEIDForUPPath(smf_context.UPPath{{NodeID: nodeID, UPF: upf}})
	seid := sm.PFCPContext["192.0.2.95"].LocalSEID

	p := &Processor{}
	request := message.NewSessionReportRequest(0, 0, seid, 1, 0,
		ie.NewReportType(0, 0, 0, 1), ie.NewDownlinkDataReport())
	require.NotPanics(t, func() {
		cause, _ := p.HandleSessionReportRequest(request, &net.UDPAddr{IP: net.ParseIP("192.0.2.95"), Port: 8805})
		require.Equal(t, ie.CauseSystemFailure, cause)
	})
}
