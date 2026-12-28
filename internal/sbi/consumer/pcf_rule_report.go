package consumer

import "github.com/free5gc/openapi/models"

// SendSMPolicyAssociationUpdateByRuleReports reports the PCC rules the SMF failed to install,
// activate or enforce (PCC Rule Error Report, TS 29.512 clause 4.2.4.15), and returns the
// policies the PCF updated in its response (clause 4.2.4.2). It takes copies of the PCF profile
// and SM policy ID so that it can run without holding the SM context lock.
func (s *npcfService) SendSMPolicyAssociationUpdateByRuleReports(
	pcfProfile *models.Nrf_NFDisc_NFProfile, smPolicyID string,
	ruleReports []models.Pcf_SMPolCtrl_RuleReport,
) (*models.Pcf_SMPolCtrl_SmPolicyDecision, []string, error) {
	return sendSMPolicyUpdate(pcfProfile, smPolicyID,
		&models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{RuleReports: ruleReports})
}
