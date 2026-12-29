package context_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func satCategoryChgDecision(suppFeat string, triggers ...models.Pcf_SMPolCtrl_PolicyControlRequestTrigger,
) *models.Pcf_SMPolCtrl_SmPolicyDecision {
	return &models.Pcf_SMPolCtrl_SmPolicyDecision{SuppFeat: suppFeat, PolicyCtrlReqTriggers: triggers}
}

// The SMF advertises SatBackhaulCategoryChg (feature 53) with the features it already supports.
func TestSmPolicySuppFeatIncludesSatBackhaulCategoryChg(t *testing.T) {
	feat, err := openapi.NewSupportedFeature(smf_context.SmPolicySuppFeat)
	require.NoError(t, err)
	require.True(t, feat.GetFeature(53))
	for _, n := range []int{1, 2, 3, 4, 6} {
		require.True(t, feat.GetFeature(n), "feature %d", n)
	}
	for _, n := range []int{5, 7, 52, 54} {
		require.False(t, feat.GetFeature(n), "feature %d", n)
	}
}

func TestSatBackhaulReport(t *testing.T) {
	sat := models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SAT_CATEGORY_CHG
	armed := satCategoryChgDecision(smf_context.SmPolicySuppFeat, sat)

	t.Run("provisioned and negotiated", func(t *testing.T) {
		smContext := newAniTestSMContext(nil)
		smContext.RecordSmPolicyDecision(armed)
		require.True(t, smContext.SatCategoryChgTriggerSet)
		require.True(t, smContext.SatBackhaulCategoryChgSupported())
		smContext.SatelliteBackhaulCat = models.SatelliteBackhaulCategory_GEO

		require.Equal(t, &models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{
			RepPolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{sat},
			SatBackhaulCategory:      models.SatelliteBackhaulCategory_GEO,
		}, smContext.SatBackhaulReport())
	})

	t.Run("no category means non-satellite", func(t *testing.T) {
		smContext := newAniTestSMContext(nil)
		smContext.RecordSmPolicyDecision(armed)

		require.Equal(t, models.SatelliteBackhaulCategory_NON_SATELLITE, smContext.SatBackhaulReport().SatBackhaulCategory)
	})

	t.Run("trigger not provisioned", func(t *testing.T) {
		smContext := newAniTestSMContext(nil)
		smContext.RecordSmPolicyDecision(satCategoryChgDecision(smf_context.SmPolicySuppFeat))
		require.Nil(t, smContext.SatBackhaulReport())
	})

	t.Run("feature not negotiated", func(t *testing.T) {
		smContext := newAniTestSMContext(nil)
		smContext.RecordSmPolicyDecision(satCategoryChgDecision("2f", sat))
		require.False(t, smContext.SatBackhaulCategoryChgSupported())
		require.Nil(t, smContext.SatBackhaulReport())
	})

	t.Run("trigger withdrawn by a later decision", func(t *testing.T) {
		smContext := newAniTestSMContext(nil)
		smContext.RecordSmPolicyDecision(armed)
		smContext.RecordSmPolicyDecision(satCategoryChgDecision("", models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_PLMN_CH))
		require.False(t, smContext.SatCategoryChgTriggerSet)
		require.Nil(t, smContext.SatBackhaulReport())
	})

	t.Run("no create data", func(t *testing.T) {
		smContext := &smf_context.SMContext{}
		smContext.RecordSmPolicyDecision(armed)
		require.Nil(t, smContext.SatBackhaulReport())
	})
}

func TestUpdateSatelliteBackhaulCat(t *testing.T) {
	tests := []struct {
		name        string
		current     models.SatelliteBackhaulCategory
		reported    models.SatelliteBackhaulCategory
		wantChanged bool
		wantKept    models.SatelliteBackhaulCategory
	}{
		{"terrestrial to GEO", "", models.SatelliteBackhaulCategory_GEO, true, models.SatelliteBackhaulCategory_GEO},
		{
			"GEO to LEO", models.SatelliteBackhaulCategory_GEO, models.SatelliteBackhaulCategory_LEO, true,
			models.SatelliteBackhaulCategory_LEO,
		},
		{
			"GEO to terrestrial", models.SatelliteBackhaulCategory_GEO, models.SatelliteBackhaulCategory_NON_SATELLITE, true,
			models.SatelliteBackhaulCategory_NON_SATELLITE,
		},
		{
			"same category", models.SatelliteBackhaulCategory_GEO, models.SatelliteBackhaulCategory_GEO, false,
			models.SatelliteBackhaulCategory_GEO,
		},
		{
			"no category to non-satellite", "", models.SatelliteBackhaulCategory_NON_SATELLITE, false,
			models.SatelliteBackhaulCategory_NON_SATELLITE,
		},
		{
			"non-satellite to GEO", models.SatelliteBackhaulCategory_NON_SATELLITE, models.SatelliteBackhaulCategory_GEO, true,
			models.SatelliteBackhaulCategory_GEO,
		},
		{"nothing reported", models.SatelliteBackhaulCategory_GEO, "", false, models.SatelliteBackhaulCategory_GEO},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			smContext := newAniTestSMContext(nil)
			smContext.SatelliteBackhaulCat = tt.current

			require.Equal(t, tt.wantChanged, smContext.UpdateSatelliteBackhaulCat(tt.reported))
			require.Equal(t, tt.wantKept, smContext.SatelliteBackhaulCat)
		})
	}

	t.Run("no create data", func(t *testing.T) {
		require.False(t, (&smf_context.SMContext{}).UpdateSatelliteBackhaulCat(models.SatelliteBackhaulCategory_GEO))
	})
}
