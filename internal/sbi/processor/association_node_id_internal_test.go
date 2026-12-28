package processor

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

func TestAssociationSetupRetriesUnexpectedNodeID(t *testing.T) {
	upf := &smf_context.UPF{NodeID: pfcptype.NodeID{
		NodeIdType: pfcptype.NodeIdTypeIpv4Address, IP: net.ParseIP("192.0.2.10"),
	}}
	t.Cleanup(upf.CancelAssociation)
	old := time.Unix(1700000000, 0)
	upf.SetRecoveryTimeStamp(old)
	upf.SetUPFunctionFeatures([]byte{1, 0})
	self := smf_context.GetSelf()
	retry := self.AssocFailRetryInterval
	self.AssocFailRetryInterval = time.Millisecond
	t.Cleanup(func() { self.AssocFailRetryInterval = retry })

	p := &Processor{}
	var attempts int
	p.SetActivePFCPClient(&fakeActivePFCPClient{
		setup: func(addr *net.UDPAddr) (*message.AssociationSetupResponse, error) {
			attempts++
			require.True(t, addr.IP.Equal(upf.NodeID.IP))
			id := "192.0.2.20"
			if attempts == 2 {
				require.Equal(t, old, upf.RecoveryTimeStamp())
				require.Equal(t, []byte{1, 0}, upf.UPFunctionFeatures())
				id = upf.NodeID.String()
			}
			return message.NewAssociationSetupResponse(uint32(attempts),
				ie.NewNodeIDHeuristic(id), ie.NewCause(ie.CauseRequestAccepted),
				ie.NewRecoveryTimeStamp(old.Add(time.Duration(attempts)*time.Hour)),
				ie.NewUPFunctionFeatures(0x10, 0),
			), nil
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, established := p.ensureSetupPfcpAssociation(ctx, upf, formatUPF(upf))
	require.True(t, established)
	require.Equal(t, 2, attempts)
	require.True(t, upf.RecoveryTimeStamp().Equal(old.Add(2*time.Hour)))
	require.Equal(t, []byte{0x10, 0}, upf.UPFunctionFeatures())
}

func TestValidateAssociationNodeID(t *testing.T) {
	ip := pfcptype.NodeID{NodeIdType: pfcptype.NodeIdTypeIpv6Address, IP: net.ParseIP("2001:db8::1")}
	fqdn := pfcptype.NodeID{NodeIdType: pfcptype.NodeIdTypeFqdn, FQDN: "UPF.Example."}
	for _, tc := range []struct {
		name     string
		expected pfcptype.NodeID
		id       *ie.IE
		match    bool
	}{
		{"IPv6", ip, ie.NewNodeIDHeuristic("2001:db8::1"), true},
		{"other IPv6", ip, ie.NewNodeIDHeuristic("2001:db8::2"), false},
		{"FQDN case and root", fqdn, ie.NewNodeIDHeuristic("upf.example"), true},
		{"other FQDN", fqdn, ie.NewNodeIDHeuristic("other.example"), false},
		{"address instead of name", fqdn, ie.NewNodeIDHeuristic("192.0.2.10"), false},
		{"missing", ip, nil, false},
		{"malformed", ip, ie.New(ie.NodeID, nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAssociationNodeID(tc.expected, &message.AssociationSetupResponse{NodeID: tc.id})
			if tc.match {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
