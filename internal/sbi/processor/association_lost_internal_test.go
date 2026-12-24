package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

// goUPFSessionSEID returns the SEID go-upf puts in a Session Modification or
// Deletion Response: it rejects with Cause 72 before it looks the session up,
// so with SEID 0.
func goUPFSessionSEID(cause uint8, localSEID uint64) uint64 {
	if cause == ie.CauseNoEstablishedPFCPAssociation {
		return 0
	}
	return localSEID
}

// TS 29.244 5.8.3: a UPF without the association, for example after a restart,
// rejects PFCP session requests with Cause 72. Every request path must then
// hand the association back to its lifecycle owner, only for Cause 72, and only
// while the association that carried the request is still the current one.
func TestNoEstablishedAssociationCauseCancelsAssociation(t *testing.T) {
	for _, path := range []struct {
		name string
		// send has the path send one request, answered with cause as go-upf
		// answers it. beforeReply runs while the request is in flight.
		send func(t *testing.T, cause uint8, beforeReply func(*smf_context.UPF)) *smf_context.UPF
	}{
		{"establishment", func(t *testing.T, cause uint8, beforeReply func(*smf_context.UPF)) *smf_context.UPF {
			p, sm, state, _ := issue1280Env(t, "accept")
			p.SetActivePFCPClient(&ruleCommitClient{establish: func(
				request *message.SessionEstablishmentRequest, localSEID uint64,
			) (*message.SessionEstablishmentResponse, error) {
				beforeReply(state.upf)
				// go-upf takes this SEID from the request's CP F-SEID, even for Cause 72.
				return message.NewSessionEstablishmentResponse(0, 0, localSEID, request.Sequence(), 0,
					ie.NewCause(cause), ie.NewNodeIDHeuristic("192.0.2.128")), nil
			}})
			ch := make(chan SendPfcpResult, 1)
			p.establishPfcpSession(sm, state, ch)
			require.Equal(t, smf_context.SessionEstablishFailed, (<-ch).Status)
			return state.upf
		}},
		{"modification", func(t *testing.T, cause uint8, beforeReply func(*smf_context.UPF)) *smf_context.UPF {
			p, sm, state, _ := issue1280Env(t, "accept")
			p.SetActivePFCPClient(&ruleCommitClient{modify: func(
				request *message.SessionModificationRequest, localSEID uint64,
			) (*message.SessionModificationResponse, error) {
				beforeReply(state.upf)
				return message.NewSessionModificationResponse(0, 0, goUPFSessionSEID(cause, localSEID),
					request.Sequence(), 0, ie.NewCause(cause)), nil
			}})
			_, err := p.sendSessionModificationRequest(sm, state)
			require.NoError(t, err, "a rejection is a valid protocol result")
			return state.upf
		}},
		{"deletion", func(t *testing.T, cause uint8, beforeReply func(*smf_context.UPF)) *smf_context.UPF {
			p, _, state, _ := issue1280Env(t, "accept")
			p.SetActivePFCPClient(&fakeActivePFCPClient{deleteCtx: func(
				_ context.Context, request *message.SessionDeletionRequest, _ *net.UDPAddr, localSEID uint64,
			) (*message.SessionDeletionResponse, error) {
				beforeReply(state.upf)
				return message.NewSessionDeletionResponse(0, 0, goUPFSessionSEID(cause, localSEID),
					request.Sequence(), 0, ie.NewCause(cause)), nil
			}})
			_, err := p.requestSessionDeletion(context.Background(), state.upf, 101, 202)
			if cause != ie.CauseNoEstablishedPFCPAssociation {
				require.Error(t, err)
			} else if err != nil {
				// Cause 72 confirms that the UPF holds no session; only the end of
				// the association during the request may still cancel it.
				require.ErrorIs(t, err, context.Canceled)
			}
			return state.upf
		}},
		{"quota delivery", func(t *testing.T, cause uint8, beforeReply func(*smf_context.UPF)) *smf_context.UPF {
			p, sm, upfs := quotaChargingSession(t, 1)
			server := chargingReleaseOrderServer(t, func(w http.ResponseWriter, r *http.Request) {
				var request models.Chf_ConvCharging_ChargingDataRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				chargingSuccess(t, w, &request, quotaInfo(upfs[0].UUID()))
			})
			sm.SelectedCHFProfile = chargingReleaseOrderProfile(
				models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING, server.URL)
			p.SetActivePFCPClient(&chargingPFCPClient{modify: func(
				request *message.SessionModificationRequest, _ *net.UDPAddr, localSEID uint64,
			) (*message.SessionModificationResponse, error) {
				beforeReply(upfs[0])
				return message.NewSessionModificationResponse(0, 0, goUPFSessionSEID(cause, localSEID),
					request.Sequence(), 0, ie.NewCause(cause)), nil
			}})
			p.ReportUsageAndUpdateQuota(sm)
			return upfs[0]
		}},
	} {
		t.Run(path.name+"/other rejection", func(t *testing.T) {
			upf := path.send(t, ie.CauseRequestRejected, func(*smf_context.UPF) {})
			require.Equal(t, smf_context.AssociationEstablished, upf.AssociationState())
		})
		t.Run(path.name+"/no association", func(t *testing.T) {
			upf := path.send(t, ie.CauseNoEstablishedPFCPAssociation, func(*smf_context.UPF) {})
			require.Equal(t, smf_context.AssociationDown, upf.AssociationState())
		})
		t.Run(path.name+"/no association after a replacement", func(t *testing.T) {
			var replacement uint64
			upf := path.send(t, ie.CauseNoEstablishedPFCPAssociation, func(upf *smf_context.UPF) {
				upf.CancelAssociation()
				upf.EstablishAssociation(context.Background())
				_, replacement = upf.AssociationStateAndGeneration()
			})
			state, generation := upf.AssociationStateAndGeneration()
			require.Equal(t, smf_context.AssociationEstablished, state)
			require.Equal(t, replacement, generation, "a late Cause 72 canceled the replacement association")
		})
	}
}

// A Cause 72 during the session deletions of a release the UPF asked for ends
// the association, and the lifecycle owner may set up a new one before the
// release finishes. The release must leave that new association alone.
func TestUPFRequestedReleaseKeepsAssociationSetUpAfterCause72(t *testing.T) {
	initAssociationReleaseTestContext(t)
	nodeID := pfcptype.NodeID{
		NodeIdType: pfcptype.NodeIdTypeIpv4Address,
		IP:         net.ParseIP("192.0.2.37").To4(),
	}
	upf := smf_context.NewUPF(&nodeID, nil)
	t.Cleanup(func() { smf_context.RemoveUPFNodeByNodeID(nodeID) })
	upf.EstablishAssociation(context.Background())
	t.Cleanup(upf.CancelAssociation)
	smContext := smf_context.NewSMContext("imsi-release-no-association", 2)
	t.Cleanup(func() { smf_context.RemoveSMContext(smContext.Ref) })
	smContext.PFCPContext[nodeID.String()] = &smf_context.PFCPSessionContext{
		NodeID: nodeID, LocalSEID: 1101, RemoteSEID: 1201,
	}

	var replacement uint64
	p := &Processor{}
	p.SetActivePFCPClient(&fakeActivePFCPClient{
		deleteCtx: func(
			_ context.Context, request *message.SessionDeletionRequest, _ *net.UDPAddr, _ uint64,
		) (*message.SessionDeletionResponse, error) {
			return message.NewSessionDeletionResponse(0, 0, 0, request.Sequence(), 0,
				ie.NewCause(ie.CauseNoEstablishedPFCPAssociation)), nil
		},
		release: func(*net.UDPAddr) (*message.AssociationReleaseResponse, error) {
			// Stands for the lifecycle owner, which sets the association up
			// again after the Cause 72 while the release is still running.
			upf.EstablishAssociation(context.Background())
			_, replacement = upf.AssociationStateAndGeneration()
			return message.NewAssociationReleaseResponse(
				1, ie.NewNodeIDHeuristic(nodeID.String()), ie.NewCause(ie.CauseRequestAccepted),
			), nil
		},
	})
	_, afterResponse := p.UpdateAssociation(nodeID, message.NewAssociationUpdateRequest(
		1,
		ie.NewPFCPAssociationReleaseRequest(1, 0),
		ie.NewGracefulReleasePeriod(time.Second),
	), pfcpSourceOf(nodeID))
	afterResponse()

	require.NotZero(t, replacement, "the release did not reach its Association Release Request")
	state, generation := upf.AssociationStateAndGeneration()
	require.Equal(t, smf_context.AssociationEstablished, state)
	require.Equal(t, replacement, generation, "the release canceled the association set up after the Cause 72")
}

// Session work the release waits for gets a Cause 72, and the lifecycle owner
// sets the association up again before the release goes on: the release must
// leave the new association alone.
func TestUPFRequestedReleaseSkipsAssociationReplacedWhileWaiting(t *testing.T) {
	initAssociationReleaseTestContext(t)
	nodeID := pfcptype.NodeID{
		NodeIdType: pfcptype.NodeIdTypeIpv4Address,
		IP:         net.ParseIP("192.0.2.38").To4(),
	}
	upf := smf_context.NewUPF(&nodeID, nil)
	t.Cleanup(func() { smf_context.RemoveUPFNodeByNodeID(nodeID) })
	upf.EstablishAssociation(context.Background())
	t.Cleanup(upf.CancelAssociation)
	_, generation, finishSessionWork, err := upf.BeginSessionWork()
	require.NoError(t, err)

	p := &Processor{}
	p.SetActivePFCPClient(&fakeActivePFCPClient{
		release: func(*net.UDPAddr) (*message.AssociationReleaseResponse, error) {
			t.Error("Association Release Request sent over the replacement association")
			return nil, fmt.Errorf("unexpected Association Release Request")
		},
	})
	_, afterResponse := p.UpdateAssociation(nodeID, message.NewAssociationUpdateRequest(
		1,
		ie.NewPFCPAssociationReleaseRequest(1, 0),
		ie.NewGracefulReleasePeriod(time.Second),
	), pfcpSourceOf(nodeID))
	released := make(chan struct{})
	go func() {
		afterResponse()
		close(released)
	}()
	require.Eventually(t, upf.IsAssociationReleasing, time.Second, time.Millisecond)

	cancelAssociationIfLost(upf, generation, ie.CauseNoEstablishedPFCPAssociation)
	upf.EstablishAssociation(context.Background())
	_, replacement := upf.AssociationStateAndGeneration()
	finishSessionWork()
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("UPF-requested release did not finish")
	}
	state, current := upf.AssociationStateAndGeneration()
	require.Equal(t, smf_context.AssociationEstablished, state)
	require.Equal(t, replacement, current, "the release canceled the replacement association")
}
