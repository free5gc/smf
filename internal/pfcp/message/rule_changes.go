package message

import "github.com/free5gc/smf/internal/context"

// RuleChanges holds only operations encoded in one prepared request. The caller
// keeps the SM context serialized until the response and its Created IEs have
// been validated. A failed build or rejected request simply discards this set.
type RuleChanges struct {
	commits []func()
}

func (changes *RuleChanges) add(state *context.RuleState, next context.RuleState) {
	previous := *state
	changes.commits = append(changes.commits, func() {
		if *state == previous {
			*state = next
		}
	})
}

// TS 29.244 V17.10.0, 6.3.2.2 and 6.3.3.2-3: a successful
// response confirms creation or removal. A rejected request leaves prior rules in place.
func (changes *RuleChanges) addFAR(far *context.FAR) {
	operation := far.State
	changes.commits = append(changes.commits, func() {
		if far.State != operation {
			return
		}
		switch operation {
		case context.RULE_INITIAL:
			far.Installed = true
		case context.RULE_REMOVE:
			far.Installed = false
		}
		far.State = context.RULE_CREATE
	})
}

func (changes *RuleChanges) addURR(sm *context.SMContext, upfID string, id uint32) {
	previous := sm.GetUrrState(upfID, id)
	changes.commits = append(changes.commits, func() {
		if sm.GetUrrState(upfID, id) == previous {
			sm.SetUrrState(upfID, id, context.RULE_CREATE)
		}
	})
}

// Commit settles this request once. TS 29.244 V17.10.0, 6.3.2.2 and 6.3.3.2-3
// distinguish accepted operations from rejected ones. The internal state
// convention is unchanged: RULE_CREATE means no pending PDR/FAR operation,
// including an acknowledged removal; retired QERs and URRs retain RULE_REMOVE
// for the existing resource cleanup paths.
func (changes *RuleChanges) Commit() {
	for _, commit := range changes.commits {
		commit()
	}
	changes.commits = nil
}
