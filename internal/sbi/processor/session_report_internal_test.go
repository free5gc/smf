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

func TestN1N2FailureNotificationURIIdentifiesSMContext(t *testing.T) {
	self := smf_context.GetSelf()
	oldScheme, oldAddress, oldPort := self.URIScheme, self.RegisterIPv4, self.SBIPort
	t.Cleanup(func() {
		self.URIScheme, self.RegisterIPv4, self.SBIPort = oldScheme, oldAddress, oldPort
	})
	self.URIScheme = "http"
	self.RegisterIPv4 = "127.0.0.2"
	self.SBIPort = 8000

	smContext := &smf_context.SMContext{Ref: "urn:uuid:session-ref"}
	require.Equal(t,
		"http://127.0.0.2:8000"+factory.SmfCallbackUriPrefix+
			"/n1n2-failures/urn:uuid:session-ref",
		n1N2FailureNotificationURI(smContext),
	)
}

func TestN1N2TransferRetiredOnSuccessfulSetup(t *testing.T) {
	const uri = "http://amf.example/n1-n2-messages/1"
	sm := &smf_context.SMContext{Tunnel: &smf_context.UPTunnel{}}
	sm.SetPendingN1N2URI(uri)
	transfer := releasedTestSetupResponse(t).BinaryDataN2SmInformation.Content
	require.NoError(t, smf_context.HandlePDUSessionResourceSetupResponseTransfer(transfer, sm))
	require.False(t, sm.ConsumeN1N2Failure(uri), "ignore a late failure after successful activation")
}

func TestConcurrentN1N2FailuresMatchOnce(t *testing.T) {
	const uri = "http://amf.example/n1-n2-messages/1"
	sm := &smf_context.SMContext{}
	sm.SetPendingN1N2URI(uri)
	matches := make(chan bool, 2)
	for range 2 {
		go func() { matches <- sm.ConsumeN1N2Failure(uri) }()
	}
	require.NotEqual(t, <-matches, <-matches, "only one notification may consume the pending transfer")
}
