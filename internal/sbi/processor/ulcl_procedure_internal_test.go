package processor

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	business_metrics "github.com/free5gc/smf/internal/metrics/business"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/pkg/factory"
)

type ulclPFCPClient struct {
	fakeActivePFCPClient
	requests    chan ulclPFCPRequest
	reject      ulclPFCPRequest
	deletes     chan uint64
	deleteCause uint8
}

type ulclPFCPRequest struct {
	messageType uint8
	peer        byte
}

func (c *ulclPFCPClient) SendSessionEstablishmentRequest(
	_ context.Context, req *message.SessionEstablishmentRequest, addr *net.UDPAddr, localSEID uint64,
) (*message.SessionEstablishmentResponse, error) {
	peer := ulclPFCPRequest{req.MessageType(), addr.IP.To4()[3]}
	c.requests <- peer
	if peer == c.reject {
		return message.NewSessionEstablishmentResponse(0, 0, localSEID, req.Sequence(), 0,
			ie.NewNodeID("", "", addr.IP.String()), ie.NewCause(ie.CauseNoResourcesAvailable)), nil
	}
	return message.NewSessionEstablishmentResponse(0, 0, localSEID, req.Sequence(), 0,
		ie.NewNodeID("", "", addr.IP.String()), ie.NewCause(ie.CauseRequestAccepted),
		ie.NewFSEID(localSEID+1000, addr.IP.To4(), nil)), nil
}

func (c *ulclPFCPClient) SendSessionModificationRequest(
	_ context.Context, req *message.SessionModificationRequest, addr *net.UDPAddr, localSEID uint64,
) (*message.SessionModificationResponse, error) {
	peer := ulclPFCPRequest{req.MessageType(), addr.IP.To4()[3]}
	c.requests <- peer
	cause := ie.CauseRequestAccepted
	if peer == c.reject {
		cause = ie.CauseNoResourcesAvailable
	}
	return message.NewSessionModificationResponse(0, 0, localSEID, req.Sequence(), 0, ie.NewCause(cause)), nil
}

func (c *ulclPFCPClient) SendSessionDeletionRequest(
	_ context.Context, req *message.SessionDeletionRequest, _ *net.UDPAddr, localSEID uint64,
) (*message.SessionDeletionResponse, error) {
	c.deletes <- req.SEID()
	cause := c.deleteCause
	if cause == 0 {
		cause = ie.CauseRequestAccepted
	}
	return message.NewSessionDeletionResponse(0, 0, localSEID, req.Sequence(), 0, ie.NewCause(cause)), nil
}

func newULCLProcedureContext(
	t *testing.T, extraBranchUPF bool,
) (*smf_context.SMContext, *smf_context.DataPath, *smf_context.DataPath) {
	t.Helper()
	previousConfig := factory.SmfConfig
	self := smf_context.GetSelf()
	previousULCLSupport, previousUPI := self.ULCLSupport, self.UserPlaneInformation
	t.Cleanup(func() {
		factory.SmfConfig = previousConfig
		self.ULCLSupport = previousULCLSupport
		self.UserPlaneInformation = previousUPI
	})
	factory.SmfConfig = &factory.Config{
		Info: &factory.Info{Version: "1.0.0", Description: "static ULCL procedure test"},
		Configuration: &factory.Configuration{
			Sbi:  &factory.Sbi{RegisterIPv4: "127.0.0.1", BindingIPv4: "127.0.0.1"},
			PFCP: &factory.PFCP{ExternalAddr: "127.0.0.1", NodeID: "127.0.0.1"},
		},
	}
	require.NoError(t, smf_context.InitSmfContext(factory.SmfConfig))
	self.ULCLSupport = true
	self.UserPlaneInformation = &smf_context.UserPlaneInformation{UPFsIPtoID: make(map[string]string)}
	sm := smf_context.NewSMContext("imsi-208930000000128", 10)
	t.Cleanup(func() { smf_context.RemoveSMContext(sm.Ref) })
	sm.Smf_PDUSess_SmContextCreateData = &models.Smf_PDUSess_SmContextCreateData{Supi: sm.Identifier, Dnn: "internet"}
	sm.SelectedPDUSessionType = nasie.PDUSessType_IPv4
	sm.PDUAddress = net.IPv4(198, 51, 100, 1).To4()
	sm.SelectedSessionRuleID = "default"
	policy := &models.Pcf_SMPolCtrl_SessionRule{
		SessRuleId: "default", AuthSessAmbr: &models.Ambr{Uplink: "1000 Kbps", Downlink: "1000 Kbps"},
		AuthDefQos: &models.Pcf_SMPolCtrl_AuthorizedDefaultQos{Var5qi: 9},
	}
	sm.SessionRules[sm.SelectedSessionRuleID] = smf_context.NewSessionRule(policy)
	sm.BPManager = smf_context.NewBPManager(sm.Supi)
	sm.Tunnel.ANInformation.IPAddress = net.IPv4(198, 51, 100, 2).To4()
	sm.Tunnel.ANInformation.TEID = 40

	newUPF := func(id byte) *smf_context.UPF {
		ip := net.IPv4(192, 0, 2, id).To4()
		upf := smf_context.NewUPF(&pfcptype.NodeID{NodeIdType: pfcptype.NodeIdTypeIpv4Address, IP: ip}, nil)
		interfaceInfo := &smf_context.UPFInterfaceInfo{
			NetworkInstances: []string{sm.Dnn}, IPv4EndPointAddresses: []net.IP{ip},
		}
		upf.N3Interfaces = []*smf_context.UPFInterfaceInfo{interfaceInfo}
		upf.N9Interfaces = []*smf_context.UPFInterfaceInfo{interfaceInfo}
		upf.EstablishAssociation(context.Background())
		self.UserPlaneInformation.UPFsIPtoID[ip.String()] = upf.UUID()
		t.Cleanup(upf.CancelAssociation)
		return upf
	}
	newPath := func(upfs ...*smf_context.UPF) *smf_context.DataPath {
		path := &smf_context.DataPath{}
		var previous *smf_context.DataPathNode
		for _, upf := range upfs {
			node := smf_context.NewDataPathNode()
			node.UPF = upf
			if previous == nil {
				path.FirstDPNode = node
			} else {
				previous.AddNext(node)
				node.AddPrev(previous)
			}
			previous = node
		}
		sm.Tunnel.AddDataPath(path)
		return path
	}
	an, classifier := newUPF(10), newUPF(11)
	primary := newPath(an, classifier, newUPF(12))
	primary.IsDefaultPath = true
	require.NoError(t, primary.ActivateTunnelAndPDR(sm, 255, smf_context.PathQoSBinding{QFI: 1}))
	for _, session := range sm.PFCPContext {
		session.RemoteSEID = session.LocalSEID + 1000
	}
	branchUPFs := []*smf_context.UPF{an, classifier, newUPF(13)}
	if extraBranchUPF {
		branchUPFs = append(branchUPFs, newUPF(14))
	}
	branch := newPath(branchUPFs...)
	branch.Destination.DestinationIP = "203.0.113.0/24"
	return sm, primary, branch
}

func TestULCLProcedureStopsOnPFCPRejection(t *testing.T) {
	const establish, modify = message.MsgTypeSessionEstablishmentRequest, message.MsgTypeSessionModificationRequest
	requests := []ulclPFCPRequest{{establish, 13}, {modify, 11}, {modify, 13}, {modify, 10}}
	for _, tc := range []struct {
		name   string
		failed int
	}{
		{"establish additional anchor", 0},
		{"configure classifier", 1},
		{"configure anchor downlink", 2},
		{"configure access-side UPF", 3},
		{"all stages accepted", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, primary, branch := newULCLProcedureContext(t, false)
			client := &ulclPFCPClient{requests: make(chan ulclPFCPRequest, 8), deletes: make(chan uint64, 4)}
			processor := &Processor{}
			processor.SetActivePFCPClient(client)
			wantRequests := requests
			if tc.failed >= 0 {
				client.reject = requests[tc.failed]
				wantRequests = requests[:tc.failed+1]
			}
			result := processor.addULCLAfterModification(sm)
			var gotRequests []ulclPFCPRequest
			for len(client.requests) != 0 {
				gotRequests = append(gotRequests, <-client.requests)
			}
			require.Equal(t, wantRequests, gotRequests)
			require.True(t, primary.Activated)
			if tc.failed >= 0 {
				require.Equal(t, smf_context.SessionUpdateFailed, result)
				require.False(t, branch.Activated)
				require.Equal(t, smf_context.InitializedFail, sm.BPManager.BPStatus)
				require.Equal(t, smf_context.SessionUpdateSuccess, processor.addULCLAfterModification(sm))
				require.Empty(t, client.requests, "do not restart a partially programmed path on a later update")
				require.Empty(t, client.deletes, "do not delete existing sessions to abort this procedure")
				if tc.failed > 0 {
					anchor := sm.PFCPContext["192.0.2.13"]
					remoteSEID := anchor.RemoteSEID
					require.NotZero(t, remoteSEID)
					require.Equal(t, smf_context.SessionReleaseSuccess,
						processor.releaseSession(sm, business_metrics.RELEASE_TRIGGER_AMF_REQUESTED))
					var deleted []uint64
					for len(client.deletes) != 0 {
						deleted = append(deleted, <-client.deletes)
					}
					require.Contains(t, deleted, remoteSEID, "normal session release must still reach the failed branch")
				}
				return
			}
			require.Equal(t, smf_context.SessionUpdateSuccess, result)
			require.True(t, branch.Activated)
			require.Equal(t, smf_context.AddPSASuccess, sm.BPManager.BPStatus)
		})
	}
}

func TestULCLProcedureRollsBackNewSessionsOnPartialEstablishment(t *testing.T) {
	for _, tc := range []struct {
		name        string
		deleteCause uint8
	}{
		{"deletion accepted", ie.CauseRequestAccepted},
		{"deletion rejected", ie.CauseNoResourcesAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, _, branch := newULCLProcedureContext(t, true)
			client := &ulclPFCPClient{
				requests: make(chan ulclPFCPRequest, 8), deletes: make(chan uint64, 4),
				reject:      ulclPFCPRequest{message.MsgTypeSessionEstablishmentRequest, 14},
				deleteCause: tc.deleteCause,
			}
			processor := &Processor{}
			processor.SetActivePFCPClient(client)

			require.Equal(t, smf_context.SessionUpdateFailed, processor.addULCLAfterModification(sm))
			require.False(t, branch.Activated)
			require.Len(t, client.requests, 2)
			require.Len(t, client.deletes, 1)
			accepted := sm.PFCPContext["192.0.2.13"]
			deletedSEID := <-client.deletes
			require.Equal(t, accepted.LocalSEID+1000, deletedSEID)
			if tc.deleteCause == ie.CauseRequestAccepted {
				require.Zero(t, accepted.RemoteSEID)
			} else {
				require.Equal(t, deletedSEID, accepted.RemoteSEID, "retain the SEID for later release")
			}
			require.NotZero(t, sm.PFCPContext["192.0.2.11"].RemoteSEID, "keep the original session at the classifier")
		})
	}
}

func TestULCLProcedureAllowsColocatedAnchorAndClassifier(t *testing.T) {
	sm, _, branch := newULCLProcedureContext(t, false)
	branch.FirstDPNode.Next().AddNext(nil)
	client := &ulclPFCPClient{requests: make(chan ulclPFCPRequest, 8)}
	processor := &Processor{}
	processor.SetActivePFCPClient(client)

	require.Equal(t, smf_context.SessionUpdateSuccess, processor.addULCLAfterModification(sm))
	require.True(t, branch.Activated)
	require.Equal(t, smf_context.AddPSASuccess, sm.BPManager.BPStatus)
	require.Len(t, client.requests, 2)
	require.Equal(t, ulclPFCPRequest{message.MsgTypeSessionModificationRequest, 11}, <-client.requests)
	require.Equal(t, ulclPFCPRequest{message.MsgTypeSessionModificationRequest, 10}, <-client.requests)
}
