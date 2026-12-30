package context

import (
	"testing"

	"github.com/stretchr/testify/require"

	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi/models"
)

// A PDU session modification that adds or modifies no QoS flow (for example a
// UE-requested modification without a QoS rule, or one whose only flow is
// already set up) must still yield a decodable transfer: the optional QoS Flow
// Add or Modify Request List (SIZE(1..maxnoofQoSFlows)) is left out.
func TestBuildPDUSessionResourceModifyRequestTransferWithoutQosFlow(t *testing.T) {
	alreadySetUp := NewQoSFlow(2, &models.Pcf_SMPolCtrl_QosData{Var5qi: 9, Arp: &models.Arp{PriorityLevel: 8}})
	alreadySetUp.State = QoSFlowSet

	for name, flows := range map[string]map[uint8]*QoSFlow{
		"no additional QoS flow":          {},
		"additional QoS flow already set": {2: alreadySetUp},
	} {
		t.Run(name, func(t *testing.T) {
			smContext := newGSMTestContext()
			smContext.AdditionalQosFlows = flows

			got, err := BuildPDUSessionResourceModifyRequestTransfer(smContext)
			require.NoError(t, err)

			var decoded ngapie.PDUSessionResourceModifyRequestTransfer
			require.NoError(t, ngapie.UnmarshalBinary(got, &decoded), "transfer %x is undecodable", got)
			require.NotNil(t, decoded.ProtocolIEs)
			require.Empty(t, decoded.ProtocolIEs.List)
			// empty extensible SEQUENCE + empty ProtocolIE-Container (SIZE(0..maxProtocolIEs))
			require.Equal(t, []byte{0x00, 0x00, 0x00}, got)
		})
	}
}

// A BitRate of the PCF may have a fraction (TS 29.571 5.5.2). The NG-RAN must
// get it in the GBR QoS Flow Information as it gets a whole number.
func TestModifyRequestTransferReadsDecimalBitRates(t *testing.T) {
	smContext := newGSMTestContext()
	smContext.AdditionalQosFlows = map[uint8]*QoSFlow{2: NewQoSFlow(2, &models.Pcf_SMPolCtrl_QosData{
		Var5qi: 1, GbrUl: "64.000000 Kbps", GbrDl: "0.128 Mbps", MaxbrUl: "256 Kbps", MaxbrDl: "512.5 Kbps",
	})}
	transfer, err := BuildPDUSessionResourceModifyRequestTransfer(smContext)
	require.NoError(t, err)
	var decoded ngapie.PDUSessionResourceModifyRequestTransfer
	require.NoError(t, ngapie.UnmarshalBinary(transfer, &decoded))
	gbr := decoded.ProtocolIEs.List[0].QosFlowAddOrModifyRequestList.List[0].QosFlowLevelQosParameters.GBRQosInformation
	require.NotNil(t, gbr)
	require.EqualValues(t, 64000, gbr.GuaranteedFlowBitRateUL.Value)
	require.EqualValues(t, 128000, gbr.GuaranteedFlowBitRateDL.Value)
	require.EqualValues(t, 256000, gbr.MaximumFlowBitRateUL.Value)
	require.EqualValues(t, 512500, gbr.MaximumFlowBitRateDL.Value)
}
