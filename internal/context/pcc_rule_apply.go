package context

import (
	"fmt"
	"maps"

	"github.com/free5gc/openapi/models"
)

func (c *SMContext) checkPccRoute(decision *models.Pcf_SMPolCtrl_SmPolicyDecision, pcc *PCCRule) error {
	// TS 29.512 V17.11.0 clause 4.2.6.2.6.2: report unenforceable routing for the selected DNAI.
	// We select the first DNAI and only support profiles. Explicit N6 routing can accompany
	// a profile in the same or a separate entry for that DNAI and takes precedence on overlap.
	if _, tc := c.getSrcTgtTcData(decision.TraffContDecs, pcc.RefTcDataID()); tc != nil {
		for _, route := range tc.RouteToLocs {
			if route.Dnai == tc.RouteToLocs[0].Dnai && route.RouteInfo != nil {
				return fmt.Errorf("PCC rule %s: explicit N6 routing is unsupported for DNAI %s", pcc.PccRuleId, route.Dnai)
			}
		}
	}
	return nil
}

// preparePccRule checks, before anything is changed, that the PCC rule pcc of decision can be
// enforced: the QoS data it refers to, its QoS flow and QFI, and its flow information or the PFD of
// its application. The QFI is assigned to pcc; a QFI newly allocated is recorded in undo. It
// returns the failure code to report otherwise.
func (c *SMContext) preparePccRule(
	decision *models.Pcf_SMPolCtrl_SmPolicyDecision, pcc *PCCRule, undo *pccRuleUndo,
) (models.Pcf_SMPolCtrl_FailureCode, error) {
	id := pcc.PccRuleId
	if tgtQosID := pcc.RefQosDataID(); tgtQosID != "" {
		_, tgtQosData := c.getSrcTgtQosData(decision.QosDecs, tgtQosID)
		if tgtQosData == nil {
			return models.Pcf_SMPolCtrl_FailureCode_UNKNOWN_REF_ID,
				fmt.Errorf("PCC rule %s references missing QoS data %s", id, tgtQosID)
		}
		var qfi uint8
		if tgtQosData.DefQosFlowIndication {
			session := c.SelectedSessionRule()
			if session == nil || session.DefQosQFI == 0 || session.DefQosQFI > 63 {
				return models.Pcf_SMPolCtrl_FailureCode_NO_QOS_FLOW_BOUND,
					fmt.Errorf("PCC rule %s has no valid default QoS flow", id)
			}
			qfi = session.DefQosQFI
		} else {
			_, assigned := c.qosDataToQFI[tgtQosID]
			if qfi = c.AssignQFI(tgtQosID); qfi == 0 {
				return models.Pcf_SMPolCtrl_FailureCode_MAX_NR_QO_S_FLOW,
					fmt.Errorf("no QFI available for QoS data %s", tgtQosID)
			}
			if !assigned {
				undo.assignedQFI(tgtQosID)
			}
		}
		pcc.SetQFI(qfi)
	}

	switch {
	case len(pcc.FlowInfos) != 0:
		// validated with the other classifiers
	case pcc.AppId == "":
		return flowInfoFailureCode(pcc), fmt.Errorf("PCC rule %s has no FlowInfo and AppID", id)
	default:
		if _, err := pfdFlowDescription(pcc.AppId); err != nil {
			return flowInfoFailureCode(pcc), err
		}
	}
	return "", nil
}

// removePccRulesAndQosData removes the PCC rules and the QoS data that decision removes. It is not
// recorded in a pccRuleUndo: the removal of a PCC rule shall never fail (TS 29.512 clauses
// 4.2.3.16 and 4.2.4.15), so it is enforced even if another PCC rule of decision fails.
func (c *SMContext) removePccRulesAndQosData(decision *models.Pcf_SMPolCtrl_SmPolicyDecision) {
	for id, pccModel := range decision.PccRules {
		if pccModel != nil {
			continue
		}
		srcPcc := c.PCCRules[id]
		if srcPcc == nil {
			c.Log.Warnf("PCCRule[%s] not exist", id)
			continue
		}
		c.Log.Infof("Remove PCCRule[%s]", id)
		c.PreRemoveDataPath(srcPcc.Datapath)
		if err := checkUpPathChangeEvt(c, c.TrafficControlDatas[srcPcc.RefTcDataID()], nil); err != nil {
			c.Log.Warnf("Check UpPathChgEvent err: %v", err)
		}
		delete(c.PCCRules, id)
	}
	for id, qos := range decision.QosDecs {
		if qos == nil {
			c.RemoveQFI(id)
		}
	}
}

// pccRuleUndo records the changes ApplyPccRules makes to the SM context before the decision is
// known to be enforceable, to undo them if it is not.
type pccRuleUndo struct {
	c *SMContext
	// QoS flows of the SM context, which the data paths created replace
	qosFlows map[uint8]*QoSFlow
	undos    []func()
}

func newPccRuleUndo(c *SMContext) *pccRuleUndo {
	return &pccRuleUndo{c: c, qosFlows: maps.Clone(c.AdditionalQosFlows)}
}

// assignedQFI records the QFI newly allocated to the QoS data qosID.
func (u *pccRuleUndo) assignedQFI(qosID string) {
	u.undos = append(u.undos, func() {
		if qfi, ok := u.c.qosDataToQFI[qosID]; ok {
			u.c.QFIGenerator.FreeID(int64(qfi))
			delete(u.c.qosDataToQFI, qosID)
		}
	})
}

// retireDataPath retires the data path of a PCC rule replaced, as PreRemoveDataPath:
// its rules are set to be removed from the UPF with the next PFCP modification.
func (u *pccRuleUndo) retireDataPath(dp *DataPath) {
	c := u.c
	if dp == nil {
		return
	}
	if _, pending := c.DataPathToBeRemoved[dp.PathID]; pending {
		return
	}
	pdrStates := make(map[*PDR]RuleState)
	farStates := make(map[*FAR]RuleState)
	for node := dp.FirstDPNode; node != nil; node = node.Next() {
		for _, tunnel := range []*GTPTunnel{node.UpLinkTunnel, node.DownLinkTunnel} {
			if tunnel == nil {
				continue
			}
			for _, pdr := range append([]*PDR{tunnel.PDR}, tunnel.AdditionalPDRs...) {
				if pdr == nil {
					continue
				}
				pdrStates[pdr] = pdr.State
				if pdr.FAR != nil {
					farStates[pdr.FAR] = pdr.FAR.State
				}
			}
		}
	}
	wasDefault := dp.IsDefaultPath
	c.PreRemoveDataPath(dp)

	u.undos = append(u.undos, func() {
		delete(c.DataPathToBeRemoved, dp.PathID)
		dp.IsDefaultPath = wasDefault
		for pdr, state := range pdrStates {
			pdr.State = state
		}
		for far, state := range farStates {
			far.State = state
		}
		for node := dp.FirstDPNode; node != nil; node = node.Next() {
			for _, tunnel := range []*GTPTunnel{node.UpLinkTunnel, node.DownLinkTunnel} {
				if tunnel == nil {
					continue
				}
				for _, pdr := range append([]*PDR{tunnel.PDR}, tunnel.AdditionalPDRs...) {
					c.pdrReacquireURRs(node.UPF.UUID(), pdr)
				}
			}
		}
	})
}

// createdDataPath records the data path created for a PCC rule, which is discarded on undo: it
// was never provided to the UPF.
func (u *pccRuleUndo) createdDataPath(dp *DataPath) {
	c := u.c
	if dp == nil {
		return
	}
	u.undos = append(u.undos, func() {
		c.releaseDataPath(dp)
		c.Tunnel.RemoveDataPath(dp.PathID)
	})
}

// releaseDataPath releases the rules of a data path, possibly partly activated, that was never
// provided to the UPF: its PDRs are no longer to be created with the next PFCP modification.
func (c *SMContext) releaseDataPath(dp *DataPath) {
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
	dp.DeactivateTunnelAndPDR(c)
}

// rollback undoes the recorded changes, the last first, and restores the QoS flows.
func (u *pccRuleUndo) rollback() {
	for i := len(u.undos) - 1; i >= 0; i-- {
		u.undos[i]()
	}
	u.undos = nil
	u.c.AdditionalQosFlows = u.qosFlows
}

// pdrReacquireURRs takes back the references of pdr to its URRs released by PDRReleaseURRs.
func (c *SMContext) pdrReacquireURRs(upfId string, pdr *PDR) {
	if pdr == nil {
		return
	}
	c.UrrTableMutex.Lock()
	defer c.UrrTableMutex.Unlock()
	for _, urr := range pdr.URR {
		entry := c.UrrTable[upfId][urr.URRID]
		if entry == nil {
			continue
		}
		if entry.State == RULE_REMOVE {
			entry.State = entry.stateBeforeRemoval
		}
		entry.RefCount++
		entry.PDRIDs = append(entry.PDRIDs, pdr.PDRID)
	}
}
