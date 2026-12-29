package context

import (
	"slices"
	"time"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
)

// Access network information (NetLoc) reported to the PCF, TS 29.512 clauses 4.2.4.9 and 4.2.5.4.

// SmPolicySuppFeat lists the Npcf_SMPolicyControl features supported by the SMF
// (TS 29.512 clause 5.8): features 1 to 4, NetLoc (6) and SatBackhaulCategoryChg (53).
const SmPolicySuppFeat = "1000000000002F"

// netLocFeature is the number of the "NetLoc" feature of Npcf_SMPolicyControl (TS 29.512 clause 5.8).
const netLocFeature = 6

// RecordSmPolicyDecision keeps what the SMF needs to know about access network information
// reporting from an SM policy decision: the features negotiated with the PCF (in the decision
// creating the SM policy association) and whether the AN_INFO policy control request trigger is set.
func (c *SMContext) RecordSmPolicyDecision(decision *models.Pcf_SMPolCtrl_SmPolicyDecision) {
	if decision == nil {
		return
	}
	if decision.SuppFeat != "" {
		c.SmPolicySuppFeat = decision.SuppFeat
	}
	// Provided triggers replace the previously provided ones.
	if decision.PolicyCtrlReqTriggers != nil {
		c.AnInfoTriggerSet = slices.Contains(decision.PolicyCtrlReqTriggers,
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO)
		c.recordSatCategoryChgTrigger(decision.PolicyCtrlReqTriggers)
	}
}

// NetLocSupported reports whether the NetLoc feature is negotiated with the PCF.
func (c *SMContext) NetLocSupported() bool {
	suppFeat, err := openapi.NewSupportedFeature(c.SmPolicySuppFeat)
	return err == nil && suppFeat.GetFeature(netLocFeature)
}

// UpdateAccessNetworkInfo keeps the UE location and time zone received from the AMF current, and
// the time the UE location is received, from which the time it was last known is derived when only
// its age is provided (see userLocationTime).
func (c *SMContext) UpdateAccessNetworkInfo(ueLocation *models.UserLocation, ueTimeZone string) {
	if c.Smf_PDUSess_SmContextCreateData == nil {
		return
	}
	if ueLocation != nil {
		c.UeLocation = ueLocation
		c.ueLocationReceivedAt = time.Now()
	}
	if ueTimeZone != "" {
		c.UeTimeZone = ueTimeZone
	}
}

// PolicyUserLocation returns the UE location to provide to the PCF, or nil if not available.
func (c *SMContext) PolicyUserLocation() *models.UserLocation {
	if c.Smf_PDUSess_SmContextCreateData == nil || c.UeLocation == nil {
		return nil
	}
	return policyUserLocation(c.UeLocation)
}

// policyUserLocation returns a copy of ueLocation valid for the PCF.
func policyUserLocation(ueLocation *models.UserLocation) *models.UserLocation {
	location := *ueLocation
	if location.NrLocation != nil && location.NrLocation.AgeOfLocationInformation < 0 {
		nrLoc := *location.NrLocation
		nrLoc.AgeOfLocationInformation = 0
		location.NrLocation = &nrLoc
	}
	return &location
}

// userLocationTime returns the time the UE location was last known, or nil if not available. It is
// provided to the PCF in "userLocationInfoTime" (TS 29.512 clauses 4.2.4.9 and 4.2.5.4): the
// ueLocationTimestamp if provided, otherwise derived from the ageOfLocationInformation (in minutes,
// TS 29.571) of the UE location received at receivedAt (NOTE 1 of TS 29.512 clauses 4.2.4.9 and
// 4.2.5.4). An age of 0 cannot be told apart from an absent one, so no time is derived from it.
func userLocationTime(ueLocation *models.UserLocation, receivedAt time.Time) *time.Time {
	var timestamp *time.Time
	var age int32
	switch {
	case ueLocation == nil:
		return nil
	case ueLocation.NrLocation != nil:
		timestamp, age = ueLocation.NrLocation.UeLocationTimestamp, ueLocation.NrLocation.AgeOfLocationInformation
	case ueLocation.EutraLocation != nil:
		timestamp, age = ueLocation.EutraLocation.UeLocationTimestamp, ueLocation.EutraLocation.AgeOfLocationInformation
	default:
		return nil
	}
	if timestamp != nil {
		return timestamp
	}
	if age <= 0 || receivedAt.IsZero() {
		return nil
	}
	locationTime := receivedAt.Add(-time.Duration(age) * time.Minute).UTC()
	return &locationTime
}

// PolicyUeTimeZone returns the UE time zone to provide to the PCF, or "" if not available.
func (c *SMContext) PolicyUeTimeZone() string {
	if c.Smf_PDUSess_SmContextCreateData == nil {
		return ""
	}
	return c.UeTimeZone
}

// PolicyServingNetwork returns the serving PLMN (or SNPN) to provide to the PCF, or nil if not available.
func (c *SMContext) PolicyServingNetwork() *models.PlmnIdNid {
	if c.Smf_PDUSess_SmContextCreateData == nil || c.ServingNetwork == nil {
		return nil
	}
	return &models.PlmnIdNid{
		Mcc: c.ServingNetwork.Mcc,
		Mnc: c.ServingNetwork.Mnc,
		Nid: c.ServingNetwork.Nid,
	}
}

// AccessNetworkInfo is the access network information the PCF requests: the UE location and/or
// the UE time zone.
type AccessNetworkInfo struct {
	Location bool
	TimeZone bool
}

// AccessNetworkInfoReport returns the SM policy update reporting the access network information
// requested by the PCF in decision (TS 29.512 clause 4.2.4.9), or nil if none is requested, with
// the information the SMF has. missing is the requested information the SMF does not have, to get
// from the AMF (see CompleteAccessNetworkInfoReport).
func (c *SMContext) AccessNetworkInfoReport(
	decision *models.Pcf_SMPolCtrl_SmPolicyDecision,
) (report *models.Pcf_SMPolCtrl_SmPolicyUpdateContextData, missing AccessNetworkInfo) {
	if decision == nil || !c.AnInfoTriggerSet || !c.NetLocSupported() {
		return nil, missing
	}
	var requested AccessNetworkInfo
	for _, ruleData := range decision.LastReqRuleData {
		for _, reqData := range ruleData.ReqData {
			switch reqData {
			case models.Pcf_SMPolCtrl_RequestedRuleDataType_USER_LOC_INFO:
				requested.Location = true
			case models.Pcf_SMPolCtrl_RequestedRuleDataType_MS_TIME_ZONE:
				requested.TimeZone = true
			}
		}
	}
	if !requested.Location && !requested.TimeZone {
		return nil, missing
	}
	report = &models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{
		RepPolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_AN_INFO,
		},
	}
	if requested.Location {
		if report.UserLocationInfo = c.PolicyUserLocation(); report.UserLocationInfo == nil {
			missing.Location = true
			// User location not available: the serving network instead
			report.ServingNetwork = c.PolicyServingNetwork()
		}
		report.UserLocationInfoTime = userLocationTime(report.UserLocationInfo, c.ueLocationReceivedAt)
	}
	if requested.TimeZone {
		if report.UeTimeZone = c.PolicyUeTimeZone(); report.UeTimeZone == "" {
			missing.TimeZone = true
		}
	}
	return report, missing
}

// CompleteAccessNetworkInfoReport completes report with the UE location (received at receivedAt) and
// time zone the AMF provides, if any.
func CompleteAccessNetworkInfoReport(report *models.Pcf_SMPolCtrl_SmPolicyUpdateContextData,
	ueLocation *models.UserLocation, receivedAt time.Time, ueTimeZone string,
) {
	if ueLocation != nil {
		report.UserLocationInfo = policyUserLocation(ueLocation)
		report.UserLocationInfoTime = userLocationTime(ueLocation, receivedAt)
		report.ServingNetwork = nil
	}
	if ueTimeZone != "" {
		report.UeTimeZone = ueTimeZone
	}
}

// SmPolicyDeleteData returns the data provided to the PCF when terminating the SM policy
// association: the access network information if NetLoc is supported (TS 29.512 clauses 4.2.5.2
// and 4.2.5.4).
func (c *SMContext) SmPolicyDeleteData() models.Pcf_SMPolCtrl_SmPolicyDeleteData {
	var deleteData models.Pcf_SMPolCtrl_SmPolicyDeleteData
	if !c.NetLocSupported() {
		return deleteData
	}
	if deleteData.UserLocationInfo = c.PolicyUserLocation(); deleteData.UserLocationInfo == nil {
		deleteData.ServingNetwork = c.PolicyServingNetwork()
	}
	deleteData.UserLocationInfoTime = userLocationTime(deleteData.UserLocationInfo, c.ueLocationReceivedAt)
	deleteData.UeTimeZone = c.PolicyUeTimeZone()
	return deleteData
}

// PendingAccessNetworkInfo is an access network information report waiting for the information the
// AMF could not provide immediately, which it notifies later (TS 29.512 clause 4.2.4.9).
type PendingAccessNetworkInfo struct {
	Report  *models.Pcf_SMPolCtrl_SmPolicyUpdateContextData
	Missing AccessNetworkInfo
	// PCF to report to, copied so that the report can be sent without the SM context lock
	PcfProfile models.Nrf_NFDisc_NFProfile
	SmPolicyID string
}

// AddPendingAccessNetworkInfo keeps report until the missing information is provided.
func (c *SMContext) AddPendingAccessNetworkInfo(pending *PendingAccessNetworkInfo) {
	c.pendingAccessNetworkInfo = append(c.pendingAccessNetworkInfo, pending)
}

// RemovePendingAccessNetworkInfo stops waiting for the information of pending, and reports whether
// it was still waiting.
func (c *SMContext) RemovePendingAccessNetworkInfo(pending *PendingAccessNetworkInfo) bool {
	for i, p := range c.pendingAccessNetworkInfo {
		if p == pending {
			c.pendingAccessNetworkInfo = slices.Delete(c.pendingAccessNetworkInfo, i, i+1)
			return true
		}
	}
	return false
}

// CompletePendingAccessNetworkInfo completes the pending reports with the UE location and time zone
// provided by the AMF, keeps them current in the SM context, and returns the reports that are no
// longer missing any information, which are not pending anymore.
func (c *SMContext) CompletePendingAccessNetworkInfo(
	ueLocation *models.UserLocation, ueTimeZone string,
) []*PendingAccessNetworkInfo {
	c.UpdateAccessNetworkInfo(ueLocation, ueTimeZone)
	var completed []*PendingAccessNetworkInfo
	c.pendingAccessNetworkInfo = slices.DeleteFunc(c.pendingAccessNetworkInfo,
		func(pending *PendingAccessNetworkInfo) bool {
			if pending.Missing.Location && ueLocation != nil {
				CompleteAccessNetworkInfoReport(pending.Report, ueLocation, c.ueLocationReceivedAt, "")
				pending.Missing.Location = false
			}
			if pending.Missing.TimeZone && ueTimeZone != "" {
				CompleteAccessNetworkInfoReport(pending.Report, nil, time.Time{}, ueTimeZone)
				pending.Missing.TimeZone = false
			}
			if pending.Missing.Location || pending.Missing.TimeZone {
				return false
			}
			completed = append(completed, pending)
			return true
		})
	return completed
}

// AccessNetworkInfoFromAmfReports returns the UE location and time zone of AMF event reports
// (LOCATION_REPORT and TIMEZONE_REPORT, TS 29.518 clause 6.2.6.2.5).
func AccessNetworkInfoFromAmfReports(
	reports []models.Amf_EvtExpos_AmfEventReport,
) (ueLocation *models.UserLocation, ueTimeZone string) {
	for _, report := range reports {
		switch report.Type {
		case models.Amf_EvtExpos_AmfEventType_LOCATION_REPORT:
			if report.Location != nil {
				ueLocation = report.Location
			}
		case models.Amf_EvtExpos_AmfEventType_TIMEZONE_REPORT:
			if report.Timezone != "" {
				ueTimeZone = report.Timezone
			}
		}
	}
	return ueLocation, ueTimeZone
}
