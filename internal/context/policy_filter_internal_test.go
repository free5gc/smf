package context

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/util/idgenerator"
)

func TestNASPacketFiltersAcceptHostAddresses(t *testing.T) {
	for _, tc := range []struct {
		name           string
		remote         string
		local          string
		expectedRemote string
		expectedLocal  string
	}{
		{"IPv4 hosts", "192.0.2.10", "10.60.0.1", "192.0.2.10/32", "10.60.0.1/32"},
		{"IPv6 hosts", "2001:db8::10", "2001:db8::1", "2001:db8::10/128", "2001:db8::1/128"},
		{"CIDR addresses", "192.0.2.0/24", "10.60.0.0/16", "192.0.2.0/24", "10.60.0.0/16"},
		{"wildcard addresses", "any", "assigned", "any", "assigned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := &SMContext{
				PacketFilterIDGenerator: idgenerator.NewGenerator(1, 255),
				PacketFilterIDToNASPFID: make(map[string]uint8),
			}
			filters, err := BuildNASPacketFiltersFromFlowInformation(&models.Pcf_SMPolCtrl_FlowInformation{
				FlowDescription: fmt.Sprintf("permit out 17 from %s 5201 to %s", tc.remote, tc.local),
				FlowDirection:   models.Pcf_SMPolCtrl_FlowDirectionRm_DOWNLINK,
				PackFiltId:      "filter-1",
			}, sm)
			require.NoError(t, err)
			require.Len(t, filters, 1)
			require.Equal(t, tc.expectedRemote, filters[0].Contents.RemoteAddr)
			require.Equal(t, tc.expectedLocal, filters[0].Contents.LocalAddr)
			_, err = filters[0].Contents.MarshalBinary()
			require.NoError(t, err)
		})
	}
}

func TestNASQoSFlowDescriptionAcceptsDecimalRates(t *testing.T) {
	flow := NewQoSFlow(3, &models.Pcf_SMPolCtrl_QosData{
		Var5qi: 2,
		GbrUl:  "1000.000000 Kbps", GbrDl: "2.5 Mbps",
		MaxbrUl: "3000.000000 Kbps", MaxbrDl: "4.5 Mbps",
	})
	description, err := flow.BuildNasQoSDesc(nasie.QFD_Create)
	require.NoError(t, err)
	require.Equal(t, "1000 Kbps", description.GFBRUplink)
	require.Equal(t, "2500 Kbps", description.GFBRDownlink)
	require.Equal(t, "3000 Kbps", description.MFBRUplink)
	require.Equal(t, "4500 Kbps", description.MFBRDownlink)
	descriptions := nasie.QosFlowDescs{Descs: []nasie.QosFlowDesc{description}}
	_, err = descriptions.MarshalBinary()
	require.NoError(t, err)
}
