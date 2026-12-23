package context_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/factory"
)

const testUPFNodeID = "127.0.0.99"

func TestUpNodesFromConfigurationRejectsNilEntries(t *testing.T) {
	testCases := []struct {
		name    string
		topo    *factory.UserPlaneInformation
		wantErr bool
	}{
		{
			name: "nil upNodes entry",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{"UPF": nil},
				Links:   []*factory.UPLink{},
			},
			wantErr: true,
		},
		{
			name: "nil sNssaiUpfInfos entry",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:        "UPF",
						NodeID:      testUPFNodeID,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{nil},
					},
				},
				Links: []*factory.UPLink{},
			},
			wantErr: true,
		},
		{
			name: "sNssaiUpfInfos entry without sNssai",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:   "UPF",
						NodeID: testUPFNodeID,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{
							{DnnUpfInfoList: []*factory.DnnUpfInfoItem{}},
						},
					},
				},
				Links: []*factory.UPLink{},
			},
			wantErr: true,
		},
		{
			name: "nil dnnUpfInfoList entry",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:   "UPF",
						NodeID: testUPFNodeID,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{
							{
								SNssai:         &models.Snssai{Sst: 1},
								DnnUpfInfoList: []*factory.DnnUpfInfoItem{nil},
							},
						},
					},
				},
				Links: []*factory.UPLink{},
			},
			wantErr: true,
		},
		{
			name: "nil interfaces entry",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:                 "UPF",
						NodeID:               testUPFNodeID,
						InterfaceUpfInfoList: []*factory.InterfaceUpfInfoItem{nil},
					},
				},
				Links: []*factory.UPLink{},
			},
			wantErr: true,
		},
		{
			name: "nil pools entry",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:   "UPF",
						NodeID: testUPFNodeID,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{
							{
								SNssai: &models.Snssai{Sst: 1},
								DnnUpfInfoList: []*factory.DnnUpfInfoItem{
									{Dnn: "internet", Pools: []*factory.UEIPPool{nil}},
								},
							},
						},
					},
				},
				Links: []*factory.UPLink{},
			},
			wantErr: true,
		},
		{
			name: "nil staticPools entry",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:   "UPF",
						NodeID: testUPFNodeID,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{
							{
								SNssai: &models.Snssai{Sst: 1},
								DnnUpfInfoList: []*factory.DnnUpfInfoItem{
									{Dnn: "internet", StaticPools: []*factory.UEIPPool{nil}},
								},
							},
						},
					},
				},
				Links: []*factory.UPLink{},
			},
			wantErr: true,
		},
		{
			name: "nil links entry",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{},
				Links:   []*factory.UPLink{nil},
			},
			wantErr: true,
		},
		{
			name: "valid topology",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:   "UPF",
						NodeID: testUPFNodeID,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{
							{
								SNssai: &models.Snssai{Sst: 1},
								DnnUpfInfoList: []*factory.DnnUpfInfoItem{
									{Dnn: "internet", Pools: []*factory.UEIPPool{{Cidr: "10.60.0.0/27"}}},
								},
							},
						},
					},
				},
				Links: []*factory.UPLink{},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			upi, err := smf_context.NewUserPlaneInformation(&factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{},
				Links:   []*factory.UPLink{},
			})
			require.NoError(t, err)

			require.NotPanics(t, func() {
				err = upi.UpNodesFromConfiguration(tc.topo)
				if tc.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			})
		})
	}
}
