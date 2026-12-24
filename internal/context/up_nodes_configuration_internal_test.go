package context

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
	"github.com/free5gc/smf/pkg/factory"
)

const testUPFNodeID = "127.0.0.99"

func countUPFPoolEntries() int {
	count := 0
	upfPool.Range(func(_, _ interface{}) bool {
		count++
		return true
	})
	return count
}

func TestUpNodesFromConfigurationCleansUpCreatedUPFs(t *testing.T) {
	testCases := []struct {
		name string
		topo *factory.UserPlaneInformation
	}{
		{
			name: "nil sNssaiUpfInfos entry after UPF creation",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:   "UPF",
						NodeID: testUPFNodeID,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{
							{
								SNssai:         &models.Snssai{Sst: 1},
								DnnUpfInfoList: []*factory.DnnUpfInfoItem{},
							},
							nil,
						},
					},
				},
				Links: []*factory.UPLink{},
			},
		},
		{
			name: "nil dnnUpfInfoList entry after UPF creation",
			topo: &factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{
					"UPF": {
						Type:   "UPF",
						NodeID: testUPFNodeID,
						SNssaiInfos: []*factory.SnssaiUpfInfoItem{
							{
								SNssai: &models.Snssai{Sst: 1},
								DnnUpfInfoList: []*factory.DnnUpfInfoItem{
									{Dnn: "internet"},
									nil,
								},
							},
						},
					},
				},
				Links: []*factory.UPLink{},
			},
		},
		{
			name: "nil pools entry after UPF creation",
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
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			upi, err := NewUserPlaneInformation(&factory.UserPlaneInformation{
				UPNodes: map[string]*factory.UPNode{},
				Links:   []*factory.UPLink{},
			})
			require.NoError(t, err)

			before := countUPFPoolEntries()
			require.Error(t, upi.UpNodesFromConfiguration(tc.topo))
			require.Equal(t, before, countUPFPoolEntries())
			require.Empty(t, upi.UPFs)
		})
	}
}
