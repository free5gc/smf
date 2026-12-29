package context

import (
	"slices"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
)

// satBackhaulCategoryChgFeature is the "SatBackhaulCategoryChg" feature of Npcf_SMPolicyControl
// (TS 29.512 clause 5.8).
const satBackhaulCategoryChgFeature = 53

// SatBackhaulCategoryChgSupported reports whether the SatBackhaulCategoryChg feature is negotiated with the PCF.
func (c *SMContext) SatBackhaulCategoryChgSupported() bool {
	suppFeat, err := openapi.NewSupportedFeature(c.SmPolicySuppFeat)
	return err == nil && suppFeat.GetFeature(satBackhaulCategoryChgFeature)
}

// normalizeSatBackhaulCat returns category, with no category meaning non-satellite backhaul
// (TS 29.512 clause 5.6.2.3).
func normalizeSatBackhaulCat(category models.SatelliteBackhaulCategory) models.SatelliteBackhaulCategory {
	if category == "" {
		return models.SatelliteBackhaulCategory_NON_SATELLITE
	}
	return category
}

// UpdateSatelliteBackhaulCat keeps the satellite backhaul category the AMF reports current, and reports
// whether it changed (TS 29.502 clause 5.2.2.8.2.21).
func (c *SMContext) UpdateSatelliteBackhaulCat(category models.SatelliteBackhaulCategory) (changed bool) {
	if c.Smf_PDUSess_SmContextCreateData == nil || category == "" {
		return false
	}
	changed = normalizeSatBackhaulCat(c.SatelliteBackhaulCat) != normalizeSatBackhaulCat(category)
	c.SatelliteBackhaulCat = category
	return changed
}

// SatBackhaulReport returns the SM policy update reporting the satellite backhaul category to the PCF, or nil if
// the PCF did not provision the SAT_CATEGORY_CHG trigger (TS 29.512 clause 5.6.3.6).
func (c *SMContext) SatBackhaulReport() *models.Pcf_SMPolCtrl_SmPolicyUpdateContextData {
	if c.Smf_PDUSess_SmContextCreateData == nil || !c.SatCategoryChgTriggerSet || !c.SatBackhaulCategoryChgSupported() {
		return nil
	}
	return &models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{
		RepPolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SAT_CATEGORY_CHG,
		},
		SatBackhaulCategory: normalizeSatBackhaulCat(c.SatelliteBackhaulCat),
	}
}

// recordSatCategoryChgTrigger keeps whether the SAT_CATEGORY_CHG trigger is provisioned.
func (c *SMContext) recordSatCategoryChgTrigger(triggers []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger) {
	c.SatCategoryChgTriggerSet = slices.Contains(triggers,
		models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SAT_CATEGORY_CHG)
}
