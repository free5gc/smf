package consumer_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/sbi/consumer"
	"github.com/free5gc/smf/pkg/factory"
	"github.com/free5gc/smf/pkg/service"
)

var testConfig = factory.Config{
	Info: &factory.Info{
		Version:     "1.0.0",
		Description: "SMF procdeure test configuration",
	},
	Configuration: &factory.Configuration{
		Sbi: &factory.Sbi{
			Scheme:       "http",
			RegisterIPv4: "127.0.0.1",
			BindingIPv4:  "127.0.0.1",
			Port:         8000,
		},
	},
}

func TestSendSMPolicyAssociationUpdateByUERequestModification(t *testing.T) {
	require.NoError(t, smf_context.InitSmfContext(&testConfig))

	testCases := []struct {
		name         string
		smContext    *smf_context.SMContext
		qosRules     nasie.QosRules
		qosFlowDescs nasie.QosFlowDescs

		smPolicyDecision *models.Pcf_SMPolCtrl_SmPolicyDecision
		responseErr      error
	}{
		{
			name:             "QoSRules is nil",
			smContext:        smf_context.NewSMContext("imsi-208930000000001", 10),
			qosRules:         nasie.QosRules{},
			qosFlowDescs:     nasie.QosFlowDescs{Descs: []nasie.QosFlowDesc{{}}},
			smPolicyDecision: nil,
			responseErr:      fmt.Errorf("QoS rules missing for UE-initiated request"),
		},
		{
			name:             "QoSFlowDescs is nil",
			smContext:        smf_context.NewSMContext("imsi-208930000000001", 10),
			qosRules:         nasie.QosRules{Rules: []nasie.QosRule{{}}},
			qosFlowDescs:     nasie.QosFlowDescs{},
			smPolicyDecision: nil,
			responseErr:      fmt.Errorf("QoS Rule Operation Unknown"),
		},
	}

	mockSmf := service.NewMockSmfAppInterface(gomock.NewController(t))
	consumer, errNewConsumer := consumer.NewConsumer(mockSmf)
	if errNewConsumer != nil {
		t.Fatalf("Failed to create consumer: %+v", errNewConsumer)
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			smPolicyDecision, _, err := consumer.SendSMPolicyAssociationUpdateByUERequestModification(
				tc.smContext, tc.qosRules, tc.qosFlowDescs)

			require.Equal(t, tc.smPolicyDecision, smPolicyDecision)
			require.Equal(t, tc.responseErr.Error(), err.Error())
		})
	}
}
