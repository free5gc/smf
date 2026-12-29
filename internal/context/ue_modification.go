package context

import (
	"maps"

	"github.com/free5gc/openapi/models"
)

// UEModification belongs to one outstanding UE-requested Modification Command.
// Only policy definitions survive across N1 messages. The old N4 paths can
// already have been released when the UE answers (TS 24.501 6.4.2.3).
type UEModification struct {
	PTI             uint8
	Rollback        models.Pcf_SMPolCtrl_SmPolicyDecision
	Reported        map[string]bool
	Removed         map[string]uint8
	FilterIDs       []uint8
	previousFilters map[string]uint8
	previousRuleIDs map[string]uint8
	previousFlows   map[uint8]QoSFlow
	previousQFIs    map[string]uint8
	selectedRule    string
}

// ApplyUEPolicy saves the definitions needed to build an inverse N4 update.
// ApplyPccRules replaces the rule object even for changes to referenced data.
// Explicit removals are final, including when a different rule fails.
func (c *SMContext) ApplyUEPolicy(
	decision *models.Pcf_SMPolCtrl_SmPolicyDecision, previous map[string]*PCCRule,
) (*UEModification, error) {
	m := &UEModification{
		PTI:             c.Pti,
		selectedRule:    c.SelectedSessionRuleID,
		previousFilters: maps.Clone(c.PacketFilterIDToNASPFID),
		previousRuleIDs: maps.Clone(c.PCCRuleIDToQoSRuleID),
		previousFlows:   make(map[uint8]QoSFlow),
		previousQFIs:    make(map[string]uint8),
		Removed:         make(map[string]uint8),
		Reported:        make(map[string]bool),
	}
	undo := &m.Rollback
	undo.SessRules = make(map[string]*models.Pcf_SMPolCtrl_SessionRule)
	for id, rule := range decision.SessRules {
		if rule != nil {
			undo.SessRules[id] = nil
			if old := c.SessionRules[id]; old != nil {
				undo.SessRules[id] = old.Pcf_SMPolCtrl_SessionRule
			}
		}
	}
	if err := c.ApplySessionRules(decision); err != nil {
		return nil, err
	}

	// ApplyPccRules replaces the data maps, and can retire old flow bindings.
	qos, tc, chg := c.QosDatas, c.TrafficControlDatas, c.ChargingData
	flows := maps.Clone(c.AdditionalQosFlows)
	err := c.ApplyPccRules(decision)
	undo.PccRules = make(map[string]*models.Pcf_SMPolCtrl_PccRule)
	undo.QosDecs = make(map[string]*models.Pcf_SMPolCtrl_QosData)
	undo.TraffContDecs = make(map[string]*models.Pcf_SMPolCtrl_TrafficControlData)
	undo.ChgDecs = make(map[string]*models.Pcf_SMPolCtrl_ChargingData)
	for id, current := range c.PCCRules {
		old := previous[id]
		if old == current {
			continue
		}
		if old == nil {
			undo.PccRules[id] = nil
			continue
		}
		undo.PccRules[id] = old.Pcf_SMPolCtrl_PccRule
		if key := old.RefQosDataID(); key != "" {
			undo.QosDecs[key] = qos[key]
			if flow := flows[old.QFI]; flow != nil {
				m.previousFlows[old.QFI] = *flow
				m.previousQFIs[key] = old.QFI
			}
		}
		if key := old.RefTcDataID(); key != "" && tc[key] != nil {
			undo.TraffContDecs[key] = tc[key].Pcf_SMPolCtrl_TrafficControlData
		}
		if key := old.RefChgDataID(); key != "" {
			undo.ChgDecs[key] = chg[key]
		}
	}
	return m, err
}

// FinishUERules retains unacknowledged deletes for the next command, and
// releases their NAS identifiers only once the UE confirms the deletion.
func (m *UEModification) FinishUERules(c *SMContext, accepted bool) {
	if !accepted {
		c.PendingQoSRuleRemovals = m.Removed
		for id, ruleID := range c.PCCRuleIDToQoSRuleID {
			if m.previousRuleIDs[id] == 0 {
				c.QoSRuleIDGenerator.FreeID(int64(ruleID))
			}
		}
		c.PCCRuleIDToQoSRuleID = m.previousRuleIDs
		for _, id := range m.FilterIDs {
			c.PacketFilterIDGenerator.FreeID(int64(id))
		}
		c.PacketFilterIDToNASPFID = m.previousFilters
		return
	}
	for id, ruleID := range m.Removed {
		delete(c.PCCRuleIDToQoSRuleID, id)
		c.QoSRuleIDGenerator.FreeID(int64(ruleID))
	}
	c.PendingQoSRuleRemovals = nil
}

// RestoreUEPolicy rebuilds paths from the old definition, keeping the UE's
// QFI even when the rejected modification changed its QoS data reference.
func (m *UEModification) RestoreUEPolicy(c *SMContext) error {
	if len(m.Rollback.SessRules) != 0 {
		c.SelectedSessionRuleID = m.selectedRule
		if err := c.ApplySessionRules(&m.Rollback); err != nil {
			return err
		}
	}
	if len(m.Rollback.PccRules) == 0 {
		return nil
	}
	for key, qfi := range m.previousQFIs {
		if c.qosDataToQFI[key] != qfi {
			maps.Copy(c.qosDataToQFI, m.previousQFIs)
			c.restoreQFIReservations()
			break
		}
	}
	if err := c.ApplyPccRules(&m.Rollback); err != nil {
		return err
	}
	for qfi, flow := range m.previousFlows {
		c.AdditionalQosFlows[qfi] = &flow
	}
	return nil
}
