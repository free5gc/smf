package processor

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/factory"
)

func TestSessionReportRequestFromUPFWithoutAssociation(t *testing.T) {
	_, settingUp := newSourceTestUPF(t, "192.0.2.94")
	if !settingUp.BeginAssociationSetup() {
		t.Fatal("BeginAssociationSetup() was rejected")
	}
	t.Cleanup(settingUp.FailAssociationSetup)
	newSourceTestUPF(t, "192.0.2.96")
	_, associated := newSourceTestUPF(t, "192.0.2.95")
	associated.EstablishAssociation(context.Background())
	t.Cleanup(associated.CancelAssociation)
	p := &Processor{}

	testCases := []struct {
		name   string
		remote *net.UDPAddr
		cause  uint8
	}{
		{"UPF setting up", &net.UDPAddr{IP: net.ParseIP("192.0.2.94"), Port: 8805}, ie.CauseNoEstablishedPFCPAssociation},
		{"UPF down", &net.UDPAddr{IP: net.ParseIP("192.0.2.96"), Port: 8805}, ie.CauseNoEstablishedPFCPAssociation},
		{"associated UPF", &net.UDPAddr{IP: net.ParseIP("192.0.2.95"), Port: 8805}, ie.CauseSessionContextNotFound},
		// An associated UPF may send from an F-SEID address other than its
		// Node ID's (TS 29.244 5.8.1).
		{"other address", &net.UDPAddr{IP: net.ParseIP("198.51.100.7"), Port: 8805}, ie.CauseSessionContextNotFound},
		{"nil source", nil, ie.CauseSessionContextNotFound},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			request := message.NewSessionReportRequest(0, 0, 0xdeadbeef, 1, 0, ie.NewReportType(0, 0, 1, 0))
			cause, remoteSEID := p.HandleSessionReportRequest(request, testCase.remote)
			if cause != testCase.cause || remoteSEID != 0 {
				t.Fatalf("HandleSessionReportRequest() cause=%d SEID=%d, want cause %d SEID 0",
					cause, remoteSEID, testCase.cause)
			}
		})
	}
}

func TestSessionReportRequestChecksSessionOwner(t *testing.T) {
	require.NoError(t, smf_context.InitSmfContext(&factory.Config{
		Info: &factory.Info{Version: "1.0.0", Description: "PFCP Session Report"},
		Configuration: &factory.Configuration{
			Sbi:  &factory.Sbi{RegisterIPv4: "127.0.0.1", BindingIPv4: "127.0.0.1"},
			PFCP: &factory.PFCP{ExternalAddr: "127.0.0.1", NodeID: "127.0.0.1"},
		},
	}))
	nodeID, owner := newSourceTestUPF(t, "192.0.2.97")
	otherID, other := newSourceTestUPF(t, "192.0.2.98")
	for _, upf := range []*smf_context.UPF{owner, other} {
		upf.EstablishAssociation(context.Background())
		t.Cleanup(upf.CancelAssociation)
	}
	sm := smf_context.NewSMContext("imsi-208930000001340", 1)
	t.Cleanup(func() { smf_context.RemoveSMContext(sm.Ref) })
	sm.AllocateLocalSEIDForUPPath(smf_context.UPPath{
		{NodeID: nodeID, UPF: owner}, {NodeID: otherID, UPF: other},
	})
	session := sm.PFCPContext[nodeID.String()]
	sm.PFCPContext[otherID.String()].RemoteSEID = 202

	// Learn the addresses through the actual establishment response path.
	const seid uint64 = 201
	ip4, ip6 := net.ParseIP("198.51.100.97").To4(), net.ParseIP("2001:db8::97")
	p := &Processor{}
	p.SetActivePFCPClient(&ruleCommitClient{establish: func(
		req *message.SessionEstablishmentRequest, localSEID uint64,
	) (*message.SessionEstablishmentResponse, error) {
		return message.NewSessionEstablishmentResponse(0, 0, localSEID, req.Sequence(), 0,
			ie.NewCause(ie.CauseRequestAccepted), ie.NewNodeIDHeuristic(nodeID.String()), ie.NewFSEID(seid, ip4, ip6)), nil
	}})
	results := make(chan SendPfcpResult, 1)
	p.establishPfcpSession(sm, &PFCPState{upf: owner}, results)
	require.Equal(t, smf_context.SessionEstablishSuccess, (<-results).Status)

	request := message.NewSessionReportRequest(0, 0, session.LocalSEID, 1, 0,
		ie.NewReportType(0, 0, 0, 1), ie.NewDownlinkDataReport(ie.NewPDRID(1)))
	tests := []struct {
		name       string
		remote     *net.UDPAddr
		cause      uint8
		remoteSEID uint64
	}{
		{"owner with dynamic port", &net.UDPAddr{IP: nodeID.IP.To16(), Port: 49152}, ie.CauseRequestAccepted, seid},
		{"UP F-SEID IPv4", &net.UDPAddr{IP: ip4, Port: 8805}, ie.CauseRequestAccepted, seid},
		{"UP F-SEID IPv6", &net.UDPAddr{IP: ip6, Port: 8805}, ie.CauseRequestAccepted, seid},
		{"other UPF in same SM context", &net.UDPAddr{IP: otherID.IP, Port: 8805}, ie.CauseRequestRejected, 0},
		{"unknown source", &net.UDPAddr{IP: net.ParseIP("2001:db8::1340"), Port: 8805}, ie.CauseRequestRejected, 0},
		{"unspecified source", &net.UDPAddr{IP: net.IPv4zero}, ie.CauseRequestRejected, 0},
		{"missing IP", &net.UDPAddr{}, ie.CauseRequestRejected, 0},
		{"missing source", nil, ie.CauseRequestRejected, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cause, remoteSEID := p.HandleSessionReportRequest(request, tc.remote)
			require.Equal(t, tc.cause, cause)
			require.Equal(t, tc.remoteSEID, remoteSEID)
		})
	}

	// A malformed report must not expose the owner's SEID to another peer.
	malformed := message.NewSessionReportRequest(0, 0, session.LocalSEID, 2, 0)
	cause, remoteSEID := p.HandleSessionReportRequest(malformed, other.PFCPAddr())
	require.Equal(t, ie.CauseRequestRejected, cause)
	require.Zero(t, remoteSEID)
	cause, remoteSEID = p.HandleSessionReportRequest(malformed, owner.PFCPAddr())
	require.Equal(t, ie.CauseMandatoryIEMissing, cause)
	require.Equal(t, seid, remoteSEID)

	usage := message.NewSessionReportRequest(0, 0, session.LocalSEID, 3, 0,
		ie.NewReportType(0, 0, 1, 0), ie.NewUsageReportWithinSessionReportRequest(
			ie.NewURRID(1), ie.NewUsageReportTrigger(0, 0x08),
			ie.NewVolumeMeasurement(0x07, 300, 100, 200, 0, 0, 0),
		))
	cause, remoteSEID = p.HandleSessionReportRequest(usage, other.PFCPAddr())
	require.Equal(t, ie.CauseRequestRejected, cause)
	require.Zero(t, remoteSEID)
	require.Empty(t, sm.UrrReports)

	other.CancelAssociation()
	cause, remoteSEID = p.HandleSessionReportRequest(request, other.PFCPAddr())
	require.Equal(t, ie.CauseNoEstablishedPFCPAssociation, cause)
	require.Zero(t, remoteSEID)

	owner.CancelAssociation()
	cause, remoteSEID = p.HandleSessionReportRequest(request, &net.UDPAddr{IP: ip6, Port: 8805})
	require.Equal(t, ie.CauseNoEstablishedPFCPAssociation, cause)
	require.Equal(t, seid, remoteSEID)

	session.ForgetRemoteSession()
	require.False(t, session.MatchesReportSource(ip4))
	require.False(t, session.MatchesReportSource(ip6))
	owner.EstablishAssociation(context.Background())
	cause, remoteSEID = p.HandleSessionReportRequest(request, owner.PFCPAddr())
	require.Equal(t, ie.CauseSessionContextNotFound, cause)
	require.Zero(t, remoteSEID)
}
