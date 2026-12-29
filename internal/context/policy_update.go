package context

import (
	"maps"
	"slices"
	"strings"

	"github.com/free5gc/openapi/models"
	"github.com/free5gc/util/idgenerator"
)

// SavePolicy returns a local rollback for ApplySessionRules/ApplyPccRules.
// The caller must hold SMLock until it commits or restores the update.
// Roll back only before sending PFCP or after every attempted modification was
// definitively rejected. An unknown or partially applied update requires release.
// TS 29.512 V17.18.0, 4.2.4.15 requires retaining the previous active PCC
// definition when the failure does not also affect it; 4.2.4.21 covers session rules.
// A snapshot alone cannot establish the remote outcome of a timed-out transaction.
func (c *SMContext) SavePolicy() func() {
	restore := []func(){
		savePolicyMap(&c.SessionRules), savePolicyMap(&c.PCCRules),
		savePolicyMap(&c.TrafficControlDatas), savePolicyMap(&c.QosDatas), savePolicyMap(&c.ChargingData),
		savePolicyMap(&c.AdditionalQosFlows), savePolicyMap(&c.qosDataToQFI),
		savePolicyMap(&c.AMBRQerMap), savePolicyMap(&c.QerUpfMap), savePolicyMap(&c.ChargingInfo),
		savePolicyMap(&c.UpPathChgEarlyNotification), savePolicyMap(&c.UpPathChgLateNotification),
		savePolicyMap(&c.DataPathToBeRemoved), savePolicyMap(&c.Tunnel.DataPathPool),
		savePolicyValue(&c.SelectedSessionRuleID),
	}
	for _, rule := range c.SessionRules {
		restore = append(restore, savePolicyValue(rule))
	}
	for _, rule := range c.PCCRules {
		restore = append(restore, savePolicyValue(rule))
	}
	oldPaths := maps.Clone(c.Tunnel.DataPathPool)
	for _, path := range oldPaths {
		restore = append(restore, savePolicyValue(path))
		for node := path.FirstDPNode; node != nil; node = node.Next() {
			for _, tunnel := range []*GTPTunnel{node.UpLinkTunnel, node.DownLinkTunnel} {
				if tunnel != nil {
					copied := *tunnel
					copied.AdditionalPDRs, copied.RetiringPDRs = slices.Clone(tunnel.AdditionalPDRs), slices.Clone(tunnel.RetiringPDRs)
					restore = append(restore, func() { *tunnel = copied })
				}
			}
		}
	}
	oldSessions := maps.Clone(c.PFCPContext)
	oldPDRs, oldFARs, oldQERs := make(map[*PDR]bool), make(map[*FAR]bool), make(map[*QER]bool)
	for _, session := range c.PFCPContext {
		restore = append(restore, savePolicyMap(&session.PDRs))
		for _, pdr := range session.PDRs {
			if oldPDRs[pdr] {
				continue
			}
			oldPDRs[pdr], oldFARs[pdr.FAR] = true, true
			copied := *pdr
			copied.QER, copied.URR = slices.Clone(pdr.QER), slices.Clone(pdr.URR)
			restore = append(restore, func() { *pdr = copied }, savePolicyValue(pdr.FAR))
			for _, qer := range pdr.QER {
				oldQERs[qer] = true
				restore = append(restore, savePolicyValue(qer))
			}
			if pdr.FAR != nil && pdr.FAR.BAR != nil {
				restore = append(restore, savePolicyValue(pdr.FAR.BAR))
			}
		}
	}
	c.UrrTableMutex.Lock()
	oldURRs := make(map[*URR]bool)
	restore = append(restore, savePolicyMap(&c.UrrTable))
	for upfID, entries := range c.UrrTable {
		saved := maps.Clone(entries)
		restore = append(restore, func() { c.UrrTable[upfID] = saved })
		for _, entry := range entries {
			oldURRs[entry.Rule] = true
			copied := *entry
			copied.PDRIDs = slices.Clone(entry.PDRIDs)
			restore = append(restore, func() { *entry = copied })
		}
	}
	c.UrrTableMutex.Unlock()
	return func() {
		var cleanup []func()
		// Discard only this session's new allocations; never snapshot a global UPF pool.
		upfs := make(map[string]*UPF)
		for _, path := range c.Tunnel.DataPathPool {
			for node := path.FirstDPNode; node != nil; node = node.Next() {
				upfs[node.GetNodeIP()] = node.UPF
			}
		}
		for ip, session := range c.PFCPContext {
			upf := upfs[ip]
			if upf == nil {
				upf = GetUpfById(GetUserPlaneInformation().UPFsIPtoID[ip])
			}
			if upf == nil {
				continue
			}
			newQERs := make(map[*QER]bool)
			referencedQERs := make(map[*QER]bool)
			for id, pdr := range session.PDRs {
				if oldPDRs[pdr] {
					continue
				}
				delete(session.PDRs, id)
				cleanup = append(cleanup, func() {
					upf.pdrPool.Delete(pdr.PDRID)
					upf.pdrIDGenerator.FreeID(int64(pdr.PDRID))
				})
				if far := pdr.FAR; far != nil && !oldFARs[far] {
					cleanup = append(cleanup, func() {
						upf.farPool.Delete(far.FARID)
						upf.farIDGenerator.FreeID(int64(far.FARID))
					})
					if bar := far.BAR; bar != nil {
						cleanup = append(cleanup, func() {
							upf.barPool.Delete(bar.BARID)
							upf.barIDGenerator.FreeID(int64(bar.BARID))
						})
					}
				}
				for _, qer := range pdr.QER {
					referencedQERs[qer] = true
					if !oldQERs[qer] {
						newQERs[qer] = true
					}
				}
			}
			for key, id := range c.QerUpfMap {
				if strings.HasPrefix(key, upf.UUID()+":") {
					if qer := upf.GetQERById(id); qer != nil && !oldQERs[qer] {
						newQERs[qer] = true
					}
				}
			}
			if qer := upf.GetQERById(c.AMBRQerMap[upf.GetUUID()]); qer != nil && !oldQERs[qer] {
				newQERs[qer] = true
			}
			for qer := range newQERs {
				cleanup = append(cleanup, func() {
					upf.qerPool.Delete(qer.QERID)
					upf.qerIDGenerator.FreeID(int64(qer.QERID))
				})
			}
			for qer := range referencedQERs {
				cleanup = append(cleanup, func() {
					if err := c.releaseQER(upf, qer); err != nil {
						c.Log.Warnf("release abandoned policy QER: %v", err)
					}
				})
			}
			c.UrrTableMutex.Lock()
			for _, entry := range c.UrrTable[upf.UUID()] {
				if !oldURRs[entry.Rule] {
					cleanup = append(cleanup, func() {
						upf.urrPool.Delete(entry.Rule.URRID)
						c.UrrIDGenerator.FreeID(int64(entry.Rule.URRID))
					})
				}
			}
			c.UrrTableMutex.Unlock()
			if oldSessions[ip] == nil && session.RemoteSEID == 0 {
				seidSMContextMap.Delete(session.LocalSEID)
				delete(c.PFCPContext, ip)
			}
		}
		for id := range c.Tunnel.DataPathPool {
			if oldPaths[id] == nil {
				cleanup = append(cleanup, func() { c.Tunnel.PathIDGenerator.FreeID(id) })
			}
		}
		for _, release := range cleanup {
			release()
		}

		c.UrrTableMutex.Lock()
		for _, undo := range restore {
			undo()
		}
		c.UrrTableMutex.Unlock()
		c.restoreQFIReservations()
	}
}

// ApplyPccRules can release an old QFI before a later operation fails.
// Rebuild this session's small allocator so restored bindings remain reserved.
func (c *SMContext) restoreQFIReservations() {
	used := make(map[uint8]bool)
	for _, qfi := range c.qosDataToQFI {
		used[qfi] = true
	}
	if rule := c.SelectedSessionRule(); rule != nil {
		used[rule.DefQosQFI] = true
	}
	c.QFIGenerator = idgenerator.NewGenerator(2, 63)
	for range 62 {
		id, err := c.QFIGenerator.Allocate()
		if err != nil {
			c.Log.Errorf("restore policy QFI reservations: %v", err)
			break
		}
		if !used[uint8(id)] {
			c.QFIGenerator.FreeID(id)
		}
	}
}

// Restore map membership and pointer identity; mutable rule values are saved separately.
func savePolicyMap[K comparable, V any, M ~map[K]V](target *M) func() {
	saved := maps.Clone(*target)
	return func() { *target = saved }
}

func savePolicyValue[T any](target *T) func() {
	if target == nil {
		return func() {}
	}
	saved := *target
	return func() { *target = saved }
}

// RetainPolicyRemovals preserves removal intent after a failed update; removal
// shall not fail (TS 29.512 V17.18.0, 4.2.4.15 and 4.2.4.21).
func (c *SMContext) RetainPolicyRemovals(decision *models.Pcf_SMPolCtrl_SmPolicyDecision) {
	if decision == nil {
		return
	}
	c.removePccRulesAndQosData(decision)
	for id, rule := range decision.SessRules {
		if rule == nil {
			delete(c.SessionRules, id)
		}
	}

	if c.SessionRules[c.SelectedSessionRuleID] == nil {
		c.SelectedSessionRuleID = ""
		for id := range c.SessionRules {
			c.SelectedSessionRuleID = id
			break
		}
	}
}
