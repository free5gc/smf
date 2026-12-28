package context

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/free5gc/openapi/models"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/internal/util"
	"github.com/free5gc/smf/pkg/factory"
)

// SM Policy related operation

// SelectedSessionRule - return the SMF selected session rule for this SM Context
func (c *SMContext) SelectedSessionRule() *SessionRule {
	if c.SelectedSessionRuleID == "" {
		return nil
	}
	return c.SessionRules[c.SelectedSessionRuleID]
}

// RemovedSessionConditions preserves explicit nulls lost by the generated string
// field. TS 29.512 V17.18.0, 4.2.3.2 and 4.2.4.2: notifications wrap the
// decision, while successful update responses carry the decision directly.
func RemovedSessionConditions(body []byte) []string {
	if !bytes.Contains(body, []byte("null")) {
		return nil
	}
	type decision struct {
		Rules map[string]struct {
			Condition json.RawMessage `json:"refCondData"`
		} `json:"sessRules"`
	}
	var raw struct {
		decision
		Notification *decision `json:"smPolicyDecision"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	rules := raw.Rules
	if raw.Notification != nil {
		rules = raw.Notification.Rules
	}
	var removed []string
	for id, rule := range rules {
		if string(rule.Condition) == "null" {
			removed = append(removed, id)
		}
	}
	return removed
}

func (c *SMContext) ApplySessionRules(
	decision *models.Pcf_SMPolCtrl_SmPolicyDecision, removedConditions ...string,
) error {
	if decision == nil {
		return fmt.Errorf("SmPolicyDecision is nil")
	}

	// TS 29.512 V17.18.0, 4.2.4.21: preserve the active rule when a
	// replacement rate is invalid, including in UE-initiated policy updates.
	var rates map[string]*pfcptype.MBR
	if len(c.AMBRQerMap) != 0 && len(decision.SessRules) != 0 {
		rates = make(map[string]*pfcptype.MBR)
		for id, rule := range decision.SessRules {
			if rule == nil || rule.AuthSessAmbr == nil {
				continue
			}
			mbr, err := sessionAMBR(rule.AuthSessAmbr)
			if err != nil {
				return err
			}
			rates[id] = mbr
		}
	}
	previousID := c.SelectedSessionRuleID
	for id, r := range decision.SessRules {
		if r == nil {
			c.Log.Debugf("Delete SessionRule[%s]", id)
			delete(c.SessionRules, id)
		} else {
			if origRule, ok := c.SessionRules[id]; ok {
				c.Log.Debugf("Modify SessionRule[%s]: %+v", id, r)
				// TS 29.512 V17.18.0, 4.2.6.3.1 and Table 5.6.2.7-1: a partial
				// change retains omitted QoS parameters and policy references.
				updated := *r
				if updated.AuthSessAmbr == nil {
					updated.AuthSessAmbr = origRule.AuthSessAmbr
				}
				if updated.AuthDefQos == nil {
					updated.AuthDefQos = origRule.AuthDefQos
				}
				if updated.RefUmData == "" {
					updated.RefUmData = origRule.RefUmData
				}
				if updated.RefUmN3gData == "" {
					updated.RefUmN3gData = origRule.RefUmN3gData
				}
				// TS 29.512 V17.18.0, 4.2.6.3.2.1: only explicit null removes the condition.
				if updated.RefCondData == "" && !slices.Contains(removedConditions, id) {
					updated.RefCondData = origRule.RefCondData
				}
				origRule.Pcf_SMPolCtrl_SessionRule = &updated
			} else {
				c.Log.Debugf("Install SessionRule[%s]: %+v", id, r)
				c.SessionRules[id] = NewSessionRule(r)
			}
		}
	}

	if len(c.SessionRules) == 0 {
		return fmt.Errorf("ApplySessionRules: no session rule")
	}

	if c.SelectedSessionRuleID == "" ||
		c.SessionRules[c.SelectedSessionRuleID] == nil {
		// No active session rule, randomly choose a session rule to activate
		for id := range c.SessionRules {
			c.SelectedSessionRuleID = id
			break
		}
	}

	if rates != nil {
		mbr := rates[c.SelectedSessionRuleID]
		if mbr == nil && previousID != c.SelectedSessionRuleID {
			var err error
			mbr, err = sessionAMBR(c.SelectedSessionRule().AuthSessAmbr)
			if err != nil {
				return err
			}
		}
		if mbr != nil {
			c.updateSessionAMBR(*mbr)
		}
	}
	return nil
}

// TS 29.244 V17.10.0, Table 7.5.4.5-1 and 8.2.8: the shared non-GBR QER
// carries Session-AMBR in kbps. Its ID is local to each PFCP session.
func sessionAMBR(rate *models.Ambr) (*pfcptype.MBR, error) {
	if rate == nil || rate.Uplink == "" || rate.Downlink == "" {
		return nil, fmt.Errorf("missing Session-AMBR rate")
	}
	ul, err := util.PFCPBitRateKbps(rate.Uplink)
	if err != nil {
		return nil, fmt.Errorf("uplink Session-AMBR: %w", err)
	}
	dl, err := util.PFCPBitRateKbps(rate.Downlink)
	if err != nil {
		return nil, fmt.Errorf("downlink Session-AMBR: %w", err)
	}
	return &pfcptype.MBR{ULMBR: ul, DLMBR: dl}, nil
}

// TS 29.244 V17.10.0 Table 7.5.4.1-1: update only changed, established QERs.
func (c *SMContext) updateSessionAMBR(mbr pfcptype.MBR) {
	for _, session := range c.PFCPContext {
		upf := session.UPF
		if upf == nil {
			continue
		}
		id, ok := c.AMBRQerMap[upf.GetUUID()]
		if !ok {
			continue
		}
		qer := upf.GetQERById(id)
		if qer == nil || qer.State == RULE_REMOVE {
			continue
		}
		if qer.MBR != nil && *qer.MBR == mbr {
			continue
		}
		qer.MBR = &pfcptype.MBR{ULMBR: mbr.ULMBR, DLMBR: mbr.DLMBR}
		if qer.State == RULE_CREATE {
			qer.State = RULE_UPDATE
		}
	}
}

func (c *SMContext) AddQosFlow(qfi uint8, qos *models.Pcf_SMPolCtrl_QosData) {
	if session := c.SelectedSessionRule(); session != nil && qfi == session.DefQosQFI {
		return
	}
	if existing := c.AdditionalQosFlows[qfi]; existing != nil && reflect.DeepEqual(existing.QoSProfile, qos) {
		return
	}
	qosFlow := NewQoSFlow(qfi, qos)
	if qosFlow != nil {
		if existing := c.AdditionalQosFlows[qfi]; existing != nil && existing.State != QoSFlowUnset {
			// An established QoS flow is modified, not set up: the AN keeps enforcing its previous
			// QoS profile until it accepts the modification.
			qosFlow.State = QoSFlowToBeModify
			qosFlow.previousQoSProfile = existing.QoSProfile
			if existing.State == QoSFlowToBeModify {
				qosFlow.previousQoSProfile = existing.previousQoSProfile
			}
		}
		c.AdditionalQosFlows[qfi] = qosFlow
	}
}

func (c *SMContext) RemoveQosFlow(qfi uint8) {
	delete(c.AdditionalQosFlows, qfi)
}

// ApplyPccRules enforces the PCC rules of decision all together: if one of them fails, none is
// enforced and the SM context is left as it was, so that the PCC rules installed before keep their
// previous definition (TS 29.512 clauses 4.2.3.16 and 4.2.4.15). The failure is returned as a
// *PccRuleError. The PCC rules and QoS data that decision removes are removed in any case: the
// removal of a PCC rule shall never fail.
func (c *SMContext) ApplyPccRules(decision *models.Pcf_SMPolCtrl_SmPolicyDecision) error {
	if decision == nil {
		return fmt.Errorf("SmPolicyDecision is nil")
	}

	// ==========================================================
	// Level 0: removals - enforced first and never undone
	// ==========================================================
	c.removePccRulesAndQosData(decision)

	finalPccRules := make(map[string]*PCCRule)
	finalTcDatas := make(map[string]*TrafficControlData)
	finalQosDatas := make(map[string]*models.Pcf_SMPolCtrl_QosData)
	finalChgDatas := make(map[string]*models.Pcf_SMPolCtrl_ChargingData)

	// Every change made before the decision is known to be enforceable is recorded, so that it can
	// be undone.
	undo := newPccRuleUndo(c)
	// PCC rules modified because the data they refer to changed, not provisioned in decision
	var modifiedRules []string
	// fail reports the PCC rules of decision not enforced because the PCC rule id failed, once
	// the SM context is restored.
	fail := func(id string, code models.Pcf_SMPolCtrl_FailureCode, err error) error {
		undo.rollback()
		return c.newPccRuleError(decision, modifiedRules, id, ruleFailure{code: code, err: err})
	}

	// ==========================================================
	// Level 1: validation - every failure that can be found before changing anything
	// ==========================================================

	// Validate all explicit classifiers before retiring any working paths.
	for id, rule := range decision.PccRules {
		if rule != nil && len(rule.FlowInfos) != 0 {
			if _, _, err := directionalSDFFilters(rule.FlowInfos); err != nil {
				return fail(id, models.Pcf_SMPolCtrl_FailureCode_INCOR_FLOW_INFO, err)
			}
		}
	}

	pduRulesToProcess := make(map[string]*PCCRule)
	flowRulesToProcess := make(map[string]*PCCRule)

	// Helper function: queue rules to be processed in Pass 1 or Pass 2
	queueRule := func(id string, pcc *PCCRule) error {
		chgLevel, err := pcc.IdentifyChargingLevel()
		if err != nil {
			return fail(id, flowInfoFailureCode(pcc), err)
		}

		if chgLevel == PduSessionCharging {
			pduRulesToProcess[id] = pcc
		} else {
			flowRulesToProcess[id] = pcc
		}
		return nil
	}

	// 1.1 New or modified PCC rules provisioned in decision
	for id, pccModel := range decision.PccRules {
		if pccModel == nil {
			continue // removed in Level 0
		}
		if err := queueRule(id, NewPCCRule(pccModel)); err != nil {
			return err
		}
	}

	// 1.2 Scan the old rules find out which rules are modified
	for id, pcc := range c.PCCRules {
		if _, ok := decision.PccRules[id]; ok {
			continue // already handled in 1.1
		}

		tcID := pcc.RefTcDataID()
		srcTcData, tgtTcData := c.getSrcTgtTcData(decision.TraffContDecs, tcID)
		chgID := pcc.RefChgDataID()
		srcChgData, tgtChgData := c.getSrcTgtChgData(decision.ChgDecs, chgID)
		qosID := pcc.RefQosDataID()
		srcQosData, tgtQosData := c.getSrcTgtQosData(decision.QosDecs, qosID)

		if !reflect.DeepEqual(srcTcData, tgtTcData) ||
			!reflect.DeepEqual(srcQosData, tgtQosData) ||
			!reflect.DeepEqual(srcChgData, tgtChgData) {
			// rule is changed, so it needs to be re-created with new data, from a copy so that the
			// installed rule is left unchanged until the decision is enforced
			modifiedRules = append(modifiedRules, id)
			if err := queueRule(id, NewPCCRule(pcc.Pcf_SMPolCtrl_PccRule)); err != nil {
				return err
			}
		} else {
			// rule is not changed, keep using the old one
			finalPccRules[id] = pcc
			if tcID != "" {
				finalTcDatas[tcID] = tgtTcData
			}
			if qosID != "" {
				finalQosDatas[qosID] = tgtQosData
			}
			if chgID != "" {
				finalChgDatas[chgID] = tgtChgData
			}
		}
	}

	// 1.3 The QoS flow, the QFI and the flow information or PFD of each rule to process
	for _, rules := range []map[string]*PCCRule{pduRulesToProcess, flowRulesToProcess} {
		for id, pcc := range rules {
			if code, err := c.preparePccRule(decision, pcc, undo); err != nil {
				return fail(id, code, err)
			}
		}
	}

	// ==========================================================
	// Level 2：sequential execution of Two-Pass injection
	// ==========================================================

	var upPathChanges [][2]*TrafficControlData

	// Shared logic for processing each rule in Pass 1 and Pass 2
	processRule := func(id string, tgtPcc *PCCRule, pduChgDatas []*models.Pcf_SMPolCtrl_ChargingData) error {
		failed := func(code models.Pcf_SMPolCtrl_FailureCode, err error) error {
			return fail(id, code, err)
		}

		tgtTcID := tgtPcc.RefTcDataID()
		_, tgtTcData := c.getSrcTgtTcData(decision.TraffContDecs, tgtTcID)
		tgtChgID := tgtPcc.RefChgDataID()
		_, tgtChgData := c.getSrcTgtChgData(decision.ChgDecs, tgtChgID)
		tgtQosID := tgtPcc.RefQosDataID()
		_, tgtQosData := c.getSrcTgtQosData(decision.QosDecs, tgtQosID)

		var srcTcData *TrafficControlData
		if srcPcc := c.PCCRules[id]; srcPcc != nil {
			c.Log.Infof("Modify PCCRule[%s]", id)
			srcTcData = c.TrafficControlDatas[srcPcc.RefTcDataID()]
			undo.retireDataPath(srcPcc.Datapath)
		} else {
			c.Log.Infof("Install PCCRule[%s]", id)
		}

		// the main difference between Pass 1 and Pass 2: whether pduUrrs is passed in
		if err := c.CreatePccRuleDataPath(tgtPcc, tgtTcData, tgtQosData, tgtChgData, pduChgDatas); err != nil {
			return failed(models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL, err)
		}
		undo.createdDataPath(tgtPcc.Datapath)
		if err := applyFlowInfoOrPFD(c, tgtPcc); err != nil {
			return failed(flowInfoFailureCode(tgtPcc), err)
		}
		upPathChanges = append(upPathChanges, [2]*TrafficControlData{srcTcData, tgtTcData})

		finalPccRules[id] = tgtPcc
		if tgtTcID != "" {
			finalTcDatas[tgtTcID] = tgtTcData
		}
		if tgtQosID != "" {
			finalQosDatas[tgtQosID] = tgtQosData
		}
		if tgtChgID != "" {
			finalChgDatas[tgtChgID] = tgtChgData
		}
		return nil
	}

	// Pass 1: Pdu Session level charging rules (pduLevelUrrs = nil)
	for id, pcc := range pduRulesToProcess {
		if err := processRule(id, pcc, nil); err != nil {
			return err
		}
	}

	// Collect PDU-level charging data from rules created in Pass 1
	var pduChgDatas []*models.Pcf_SMPolCtrl_ChargingData
	for id, pcc := range finalPccRules {
		if chgLevel, err := pcc.IdentifyChargingLevel(); err == nil && chgLevel == PduSessionCharging && pcc.Datapath != nil {
			chgID := pcc.RefChgDataID()
			if data, ok := finalChgDatas[chgID]; ok {
				pduChgDatas = append(pduChgDatas, data)
			}
		} else if err != nil {
			return fail(id, flowInfoFailureCode(pcc), err)
		}
	}

	// Pass 2: Flow level charging rules, which need to apply PDU-level charging data to the data path
	for id, pcc := range flowRulesToProcess {
		if err := processRule(id, pcc, pduChgDatas); err != nil {
			return err
		}
	}

	// ==========================================================
	// Level 3: the decision is enforced
	// ==========================================================
	for _, change := range upPathChanges {
		if err := checkUpPathChangeEvt(c, change[0], change[1]); err != nil {
			c.Log.Warnf("Check UpPathChgEvent err: %v", err)
		}
	}
	// Release the QFIs of the QoS data no longer referred to
	for qosID := range c.qosDataToQFI {
		if finalQosDatas[qosID] == nil {
			c.RemoveQFI(qosID)
		}
	}
	c.PCCRules = finalPccRules
	c.TrafficControlDatas = finalTcDatas
	c.QosDatas = finalQosDatas
	c.ChargingData = finalChgDatas
	return c.refreshULCLQoSBindings()
}

// ApplyDcPccRulesOnDcTunnel installs only the indicated QFIs for RAN-initiated
// mobility (TS 23.502 V17.15.0 §4.14.1). A nil selection preserves the resource
// setup procedure, which uses its existing policy-based split.
func (c *SMContext) ApplyDcPccRulesOnDcTunnel(qfis map[uint8]bool) error {
	if c.DCTunnel == nil {
		c.Log.Errorf("DCTunnel is nil")
		return fmt.Errorf("DCTunnel is nil")
	}

	for id, pcc := range c.PCCRules {
		if pcc == nil || (qfis != nil && (pcc.Precedence == 255 || !qfis[pcc.QFI])) {
			continue
		}

		newPcc := &PCCRule{
			Pcf_SMPolCtrl_PccRule: &models.Pcf_SMPolCtrl_PccRule{
				FlowInfos:       make([]models.Pcf_SMPolCtrl_FlowInformation, len(pcc.FlowInfos)),
				AppId:           pcc.AppId,
				AppDescriptor:   pcc.AppDescriptor,
				ContVer:         pcc.ContVer,
				PccRuleId:       pcc.PccRuleId,
				Precedence:      pcc.Precedence,
				AfSigProtocol:   pcc.AfSigProtocol,
				AppReloc:        pcc.AppReloc,
				EasRedisInd:     pcc.EasRedisInd,
				RefQosData:      make([]string, len(pcc.RefQosData)),
				RefTcData:       make([]string, len(pcc.RefTcData)),
				RefChgData:      make([]string, len(pcc.RefChgData)),
				RefChgN3gData:   make([]string, len(pcc.RefChgN3gData)),
				RefUmData:       make([]string, len(pcc.RefUmData)),
				RefUmN3gData:    make([]string, len(pcc.RefUmN3gData)),
				RefCondData:     pcc.RefCondData,
				RefQosMon:       make([]string, len(pcc.RefQosMon)),
				AddrPreserInd:   pcc.AddrPreserInd,
				TscaiTimeDom:    pcc.TscaiTimeDom,
				DisUeNotif:      pcc.DisUeNotif,
				PackFiltAllPrec: pcc.PackFiltAllPrec,
				RefAltQosParams: make([]string, len(pcc.RefAltQosParams)),
			},
			QFI:      pcc.QFI,
			Datapath: nil,
		}

		if pcc.TscaiInputDl != nil {
			newPcc.TscaiInputDl = &models.Pcf_PolAuth_TscaiInputContainer{
				Periodicity:      pcc.TscaiInputDl.Periodicity,
				BurstArrivalTime: pcc.TscaiInputDl.BurstArrivalTime,
				SurTimeInNumMsg:  pcc.TscaiInputDl.SurTimeInNumMsg,
				SurTimeInTime:    pcc.TscaiInputDl.SurTimeInTime,
			}
		}
		if pcc.TscaiInputUl != nil {
			newPcc.TscaiInputUl = &models.Pcf_PolAuth_TscaiInputContainer{
				Periodicity:      pcc.TscaiInputUl.Periodicity,
				BurstArrivalTime: pcc.TscaiInputUl.BurstArrivalTime,
				SurTimeInNumMsg:  pcc.TscaiInputUl.SurTimeInNumMsg,
				SurTimeInTime:    pcc.TscaiInputUl.SurTimeInTime,
			}
		}
		copy(newPcc.FlowInfos, pcc.FlowInfos)
		copy(newPcc.RefQosData, pcc.RefQosData)
		copy(newPcc.RefTcData, pcc.RefTcData)
		copy(newPcc.RefChgData, pcc.RefChgData)
		copy(newPcc.RefChgN3gData, pcc.RefChgN3gData)
		copy(newPcc.RefUmData, pcc.RefUmData)
		copy(newPcc.RefUmN3gData, pcc.RefUmN3gData)
		copy(newPcc.RefQosMon, pcc.RefQosMon)
		copy(newPcc.RefAltQosParams, pcc.RefAltQosParams)

		if pcc.DdNotifCtrl != nil {
			newPcc.DdNotifCtrl = &models.Pcf_SMPolCtrl_DownlinkDataNotificationControl{
				NotifCtrlInds: make([]models.Pcf_SMPolCtrl_NotificationControlIndication, len(pcc.DdNotifCtrl.NotifCtrlInds)),
				TypesOfNotif:  make([]models.DlDataDeliveryStatus, len(pcc.DdNotifCtrl.TypesOfNotif)),
			}
			copy(newPcc.DdNotifCtrl.NotifCtrlInds, pcc.DdNotifCtrl.NotifCtrlInds)
			copy(newPcc.DdNotifCtrl.TypesOfNotif, pcc.DdNotifCtrl.TypesOfNotif)
		}
		if pcc.DdNotifCtrl2 != nil {
			newPcc.DdNotifCtrl2 = &models.Pcf_SMPolCtrl_DownlinkDataNotificationControlRm{
				NotifCtrlInds: make([]models.Pcf_SMPolCtrl_NotificationControlIndication, len(pcc.DdNotifCtrl2.NotifCtrlInds)),
				TypesOfNotif:  make([]models.DlDataDeliveryStatus, len(pcc.DdNotifCtrl2.TypesOfNotif)),
			}
			copy(newPcc.DdNotifCtrl2.NotifCtrlInds, pcc.DdNotifCtrl2.NotifCtrlInds)
			copy(newPcc.DdNotifCtrl2.TypesOfNotif, pcc.DdNotifCtrl2.TypesOfNotif)
		}

		c.DCPCCRules[id] = newPcc
	}
	var pduChgDatas []*models.Pcf_SMPolCtrl_ChargingData

	// ==========================================================
	// Pass 1: Pdu Session level charging rules of DC tunnel (pduLevelUrrs = nil)
	// ==========================================================
	for id, pcc := range c.DCPCCRules {
		if pcc == nil {
			continue
		}

		chgLevel, err := pcc.IdentifyChargingLevel()
		if err != nil {
			return err
		}
		if chgLevel == PduSessionCharging {
			tcID := pcc.RefTcDataID()
			tcData := c.TrafficControlDatas[tcID]
			chgID := pcc.RefChgDataID()
			chgData := c.ChargingData[chgID]
			qosID := pcc.RefQosDataID()
			qosData := c.QosDatas[qosID]

			if pcc.Datapath != nil {
				c.PreRemoveDataPath(pcc.Datapath)
			}

			if err2 := c.CreateDcPccRuleDataPathOnDcTunnel(pcc, tcData, qosData, chgData, nil); err2 != nil {
				if qfis != nil {
					return err2
				}
				c.Log.Errorf("CreateDcPccRuleDataPathOnDcTunnel (PDU Level) for PCCRule[%s] failed: %v", id, err2)
				continue
			}
			if err3 := applyFlowInfoOrPFD(c, pcc); err3 != nil {
				if qfis != nil {
					return err3
				}
				c.Log.Errorf("applyFlowInfoOrPFD for PCCRule[%s] failed: %v", id, err3)
				continue
			}

			c.Log.Infof("Applied PDU Level PCCRule[%s] to DCTunnel", id)

			if chgData != nil {
				pduChgDatas = append(pduChgDatas, chgData)
			}
		}
	}

	// ==========================================================
	// Pass 2 - Flow level charging rules of DC tunnel
	// ==========================================================
	for id, pcc := range c.DCPCCRules {
		if pcc == nil {
			continue
		}

		chgLevel, err := pcc.IdentifyChargingLevel()
		if err != nil {
			return err
		}
		if chgLevel != PduSessionCharging {
			tcID := pcc.RefTcDataID()
			tcData := c.TrafficControlDatas[tcID]
			chgID := pcc.RefChgDataID()
			chgData := c.ChargingData[chgID]
			qosID := pcc.RefQosDataID()
			qosData := c.QosDatas[qosID]

			if pcc.Datapath != nil {
				c.PreRemoveDataPath(pcc.Datapath)
			}

			// main difference between Pass 1 and Pass 2: whether pduChgDatas is passed in
			if err2 := c.CreateDcPccRuleDataPathOnDcTunnel(pcc, tcData, qosData, chgData, pduChgDatas); err2 != nil {
				if qfis != nil {
					return err2
				}
				c.Log.Errorf("CreateDcPccRuleDataPathOnDcTunnel (Flow Level) for PCCRule[%s] failed: %v", id, err2)
				continue
			}
			if err3 := applyFlowInfoOrPFD(c, pcc); err3 != nil {
				if qfis != nil {
					return err3
				}
				c.Log.Errorf("applyFlowInfoOrPFD for PCCRule[%s] failed: %v", id, err3)
				continue
			}

			c.Log.Infof("Applied Flow Level PCCRule[%s] to DCTunnel", id)
		}
	}

	return nil
}

func (c *SMContext) getSrcTgtTcData(
	decisionTcDecs map[string]*models.Pcf_SMPolCtrl_TrafficControlData,
	tcID string,
) (*TrafficControlData, *TrafficControlData) {
	if tcID == "" {
		return nil, nil
	}

	srcTcData := c.TrafficControlDatas[tcID]
	tgtTcData := NewTrafficControlData(decisionTcDecs[tcID])
	if tgtTcData == nil {
		// no TcData in decision, use source TcData as target TcData
		tgtTcData = srcTcData
	}
	return srcTcData, tgtTcData
}

func (c *SMContext) getSrcTgtChgData(
	decisionChgDecs map[string]*models.Pcf_SMPolCtrl_ChargingData,
	chgID string,
) (*models.Pcf_SMPolCtrl_ChargingData, *models.Pcf_SMPolCtrl_ChargingData) {
	if chgID == "" {
		return nil, nil
	}

	srcChgData := c.ChargingData[chgID]
	tgtChgData := decisionChgDecs[chgID]
	if tgtChgData == nil {
		// no TcData in decision, use source TcData as target TcData
		tgtChgData = srcChgData
	}
	return srcChgData, tgtChgData
}

func (c *SMContext) getSrcTgtQosData(
	decisionQosDecs map[string]*models.Pcf_SMPolCtrl_QosData,
	qosID string,
) (*models.Pcf_SMPolCtrl_QosData, *models.Pcf_SMPolCtrl_QosData) {
	if qosID == "" {
		return nil, nil
	}

	srcQosData := c.QosDatas[qosID]
	tgtQosData := decisionQosDecs[qosID]
	if tgtQosData == nil {
		// no TcData in decision, use source TcData as target TcData
		tgtQosData = srcQosData
		logger.CtxLog.Debugf("getSrcTgtQosData[%s]: No target QosData in decision, use source", qosID)
	} else {
		logger.CtxLog.Debugf("getSrcTgtQosData[%s]: Found target QosData in decision. Target: %+v", qosID, tgtQosData)
	}
	return srcQosData, tgtQosData
}

// Set data path PDR to REMOVE beofre sending PFCP req
func (c *SMContext) PreRemoveDataPath(dp *DataPath) {
	if dp == nil {
		return
	}
	if _, pending := c.DataPathToBeRemoved[dp.PathID]; pending {
		return
	}
	for node := dp.FirstDPNode; node != nil; node = node.Next() {
		for _, tunnel := range []*GTPTunnel{node.UpLinkTunnel, node.DownLinkTunnel} {
			if tunnel == nil {
				continue
			}
			c.PDRReleaseURRs(node.UPF.UUID(), tunnel.PDR)
			for _, pdr := range tunnel.AdditionalPDRs {
				c.PDRReleaseURRs(node.UPF.UUID(), pdr)
			}
		}
	}
	dp.RemovePDR()
	// The replacement must acquire default ownership before activation creates
	// its marking QER. Keep the old path until the PFCP update has completed.
	dp.IsDefaultPath = false
	c.DataPathToBeRemoved[dp.PathID] = dp
}

// Remove data path after receiving PFCP rsp
func (c *SMContext) PostRemoveDataPath() {
	for id, dp := range c.DataPathToBeRemoved {
		dp.DeactivateTunnelAndPDR(c)
		c.Tunnel.RemoveDataPath(id)
		delete(c.DataPathToBeRemoved, id)
	}
	c.removeRetiredULCLPDRs()
}

func applyFlowInfoOrPFD(c *SMContext, pcc *PCCRule) error {
	if len(pcc.FlowInfos) == 0 && pcc.AppId == "" {
		return fmt.Errorf("no FlowInfo and AppID")
	}

	// Apply flow description if it presents
	if len(pcc.FlowInfos) != 0 {
		return pcc.Datapath.applyFlowInfos(c, pcc.FlowInfos)
	}
	logger.CfgLog.Tracef("applyFlowInfoOrPFD %+v", pcc.FlowDescription())

	// Find PFD with AppID if no flow description presents
	flowDescription, err := pfdFlowDescription(pcc.AppId)
	if err != nil {
		return err
	}
	return pcc.UpdateDataPathFlowDescription(flowDescription)
}

// pfdFlowDescription returns the flow description of the PFD of the application appID.
func pfdFlowDescription(appID string) (string, error) {
	// TODO: Get PFD from NEF (not from config)
	var matchedPFD *factory.PfdDataForApp
	for _, pfdDataForApp := range factory.UERoutingConfig.PfdDatas {
		if pfdDataForApp.AppID == appID {
			matchedPFD = pfdDataForApp
			break
		}
	}

	// Workaround: UPF doesn't support PFD. Get FlowDescription from PFD.
	// TODO: Send PFD to UPF
	if matchedPFD == nil ||
		len(matchedPFD.Pfds) == 0 ||
		len(matchedPFD.Pfds[0].FlowDescriptions) == 0 {
		return "", fmt.Errorf("no PFD matched for AppID [%s]", appID)
	}
	return matchedPFD.Pfds[0].FlowDescriptions[0], nil
}

func checkUpPathChangeEvt(c *SMContext,
	srcTcData, tgtTcData *TrafficControlData,
) error {
	var srcRoute, tgtRoute models.RouteToLocation
	var upPathChgEvt *models.Pcf_SMPolCtrl_UpPathChgEvent

	if srcTcData == nil && tgtTcData == nil {
		c.Log.Infof("No srcTcData and tgtTcData. Nothing to do")
		return nil
	}

	// Set reference to traffic control data
	if srcTcData != nil {
		if len(srcTcData.RouteToLocs) == 0 {
			return fmt.Errorf("no RouteToLocs in srcTcData")
		}
		// TODO: Fix always choosing the first RouteToLocs as source Route
		srcRoute = srcTcData.RouteToLocs[0]
		// If no target TcData, the default UpPathChgEvent will be the one in source TcData
		upPathChgEvt = srcTcData.UpPathChgEvent
	} else {
		// No source TcData, get default route
		srcRoute = models.RouteToLocation{
			Dnai: "",
		}
	}

	if tgtTcData != nil {
		if len(tgtTcData.RouteToLocs) == 0 {
			return fmt.Errorf("no RouteToLocs in tgtTcData")
		}
		// TODO: Fix always choosing the first RouteToLocs as target Route
		tgtRoute = tgtTcData.RouteToLocs[0]
		// If target TcData is available, change UpPathChgEvent to the one in target TcData
		upPathChgEvt = tgtTcData.UpPathChgEvent
	} else {
		// No target TcData in decision, roll back to the default route
		tgtRoute = models.RouteToLocation{
			Dnai: "",
		}
	}

	if !reflect.DeepEqual(srcRoute, tgtRoute) {
		c.BuildUpPathChgEventExposureNotification(upPathChgEvt, &srcRoute, &tgtRoute)
	}

	return nil
}

// pccRuleUpPath is the path of a PCC rule's data: to a UPF that serves the DNAI of its
// route, or, for a rule that routes to no location (as the default PCC rule), to the
// session's anchor, which holds the UE's address.
func (c *SMContext) pccRuleUpPath(param *UPFSelectionParams) UPPath {
	if param.Dnai == "" {
		return GetUserPlaneInformation().GetDefaultUserPlanePathByDNNAndUPF(param, c.SelectedUPF)
	}
	return GetUserPlaneInformation().GetDefaultUserPlanePathByDNN(param)
}

func (c *SMContext) CreatePccRuleDataPath(pccRule *PCCRule,
	tcData *TrafficControlData, qosData *models.Pcf_SMPolCtrl_QosData,
	chgData *models.Pcf_SMPolCtrl_ChargingData, pduChgDatas []*models.Pcf_SMPolCtrl_ChargingData,
) error {
	var targetRoute models.RouteToLocation
	if tcData != nil && len(tcData.RouteToLocs) > 0 {
		targetRoute = tcData.RouteToLocs[0]
	}
	param := &UPFSelectionParams{
		Dnn: c.Dnn,
		SNssai: &SNssai{
			Sst: c.SNssai.Sst,
			Sd:  c.SNssai.Sd,
		},
		Dnai: targetRoute.Dnai,
	}
	createdUpPath := c.pccRuleUpPath(param)
	createdDataPath := GenerateDataPath(createdUpPath)
	if createdDataPath == nil {
		return fmt.Errorf("fail to create data path for pcc rule[%s]", pccRule.PccRuleId)
	}
	c.Log.Tracef("CreatePccRuleDataPath: pcc rule: %+v", pccRule)

	// Try to use a default pcc rule as default data path
	if c.Tunnel.DataPathPool.GetDefaultPath() == nil &&
		pccRule.Precedence == 255 {
		createdDataPath.IsDefaultPath = true
	}

	qfi := pccRule.QFI
	if pccRule.RefQosDataID() == "" {
		qfi = c.SelectedSessionRule().DefQosQFI
	}
	binding := PathQoSBinding{QFI: qfi, QosData: qosData}
	if err := createdDataPath.ActivateTunnelAndPDR(c, uint32(pccRule.Precedence), binding); err != nil {
		// The rules of the partly activated data path are not to be provided to the UPF.
		c.releaseDataPath(createdDataPath)
		return err
	}
	pccRule.SetQFI(qfi)
	c.Tunnel.AddDataPath(createdDataPath)
	pccRule.Datapath = createdDataPath
	pccRule.AddDataPathForwardingParameters(c, &targetRoute)

	if chgLevel, err := pccRule.IdentifyChargingLevel(); err != nil {
		c.Log.Warnf("fail to identify charging level[%+v] for pcc rule[%s]", err, pccRule.PccRuleId)
	} else {
		pccRule.Datapath.AddChargingRules(c, chgLevel, chgData, pduChgDatas)
	}

	if pccRule.RefQosDataID() != "" {
		c.AddQosFlow(pccRule.QFI, qosData)
	}
	return nil
}

func (c *SMContext) CreateDcPccRuleDataPathOnDcTunnel(pccRule *PCCRule,
	tcData *TrafficControlData, qosData *models.Pcf_SMPolCtrl_QosData,
	chgData *models.Pcf_SMPolCtrl_ChargingData, pduChgDatas []*models.Pcf_SMPolCtrl_ChargingData,
) error {
	var targetRoute models.RouteToLocation
	if tcData != nil && len(tcData.RouteToLocs) > 0 {
		targetRoute = tcData.RouteToLocs[0]
	}
	param := &UPFSelectionParams{
		Dnn: c.Dnn,
		SNssai: &SNssai{
			Sst: c.SNssai.Sst,
			Sd:  c.SNssai.Sd,
		},
		Dnai: targetRoute.Dnai,
	}
	createdUpPath := c.pccRuleUpPath(param)
	createdDataPath := GenerateDataPath(createdUpPath)
	if createdDataPath == nil {
		return fmt.Errorf("fail to create data path on DCTunnel for pcc rule[%s]", pccRule.PccRuleId)
	}
	c.Log.Infof("CreatePccRuleDataPathOnDctunnel: pcc rule: %+v", pccRule)

	// Try to use a default pcc rule as default data path
	if c.DCTunnel.DataPathPool.GetDefaultPath() == nil &&
		pccRule.Precedence == 255 {
		createdDataPath.IsDefaultPath = true
	}

	qfi := pccRule.QFI
	if pccRule.RefQosDataID() == "" {
		qfi = c.SelectedSessionRule().DefQosQFI
	}
	binding := PathQoSBinding{QFI: qfi, QosData: qosData}
	if err := createdDataPath.ActivateDcTunnelAndPDR(c, uint32(pccRule.Precedence), binding); err != nil {
		return err
	}
	pccRule.SetQFI(qfi)
	c.DCTunnel.AddDataPath(createdDataPath)
	pccRule.Datapath = createdDataPath
	pccRule.AddDataPathForwardingParametersOnDcTunnel(c, &targetRoute)

	if chgLevel, err := pccRule.IdentifyChargingLevel(); err != nil {
		c.Log.Warnf("fail to identify charging level[%+v] for pcc rule[%s]", err, pccRule.PccRuleId)
	} else {
		pccRule.Datapath.AddChargingRules(c, chgLevel, chgData, pduChgDatas)
	}

	if pccRule.RefQosDataID() != "" {
		c.AddQosFlow(pccRule.QFI, qosData)
	}

	return nil
}
