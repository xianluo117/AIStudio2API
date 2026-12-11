package app

import (
	"bytes"
	"context"
	"time"
)

type flowCreditsTarget struct {
	id, directory string
	state         flowConnection
	raw           []byte
}

func (manager *runtimeManager) runFlowCredits(ctx context.Context) {
	flow := manager.flow
	if flow == nil || flow.checkInterval == 0 {
		return
	}
	for ctx.Err() == nil {
		manager.refreshFlowCredits(ctx)
		timer := time.NewTimer(flow.checkInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (manager *runtimeManager) flowCreditsTargets() []flowCreditsTarget {
	current, release := manager.accountAdmin()
	defer release()
	admin, ok := current.(*runtimeAdmin)
	if !ok {
		return nil
	}
	var targets []flowCreditsTarget
	for _, status := range admin.pool.AdminStatus() {
		account, err := admin.pool.Account(status.ID)
		if err != nil {
			continue
		}
		state, raw := manager.flow.readConnection(account.Directory)
		if raw != nil && state.Status == "connected" {
			targets = append(targets, flowCreditsTarget{status.ID, account.Directory, state, raw})
		}
	}
	return targets
}

func (manager *runtimeManager) refreshFlowCredits(ctx context.Context) {
	for _, target := range manager.flowCreditsTargets() {
		if ctx.Err() != nil {
			return
		}
		if err := manager.refreshFlowAccountCredits(ctx, target); err != nil && ctx.Err() == nil {
			manager.requests.log("flow", "WARN", "Flow 积分查询失败，保留上次余额", "error", err)
		}
	}
}

func (manager *runtimeManager) refreshFlowAccountCredits(ctx context.Context, target flowCreditsTarget) error {
	flow := manager.flow
	result, err := flow.client.CheckCredits(ctx, target.state.ID, target.id)
	if err != nil {
		return err
	}
	current, release := manager.accountAdmin()
	defer release()
	admin, ok := current.(*runtimeAdmin)
	if !ok || ctx.Err() != nil {
		return ctx.Err()
	}
	account, err := admin.pool.Account(target.id)
	if err != nil || account.Directory != target.directory {
		return nil
	}
	changed, err := flow.commitCredits(target, result.ID, *result.Credits)
	if changed {
		manager.requests.publishAccounts(admin.pool, admin.store)
	}
	return err
}

func (flow *flowBackend) commitCredits(target flowCreditsTarget, sidecarID int64, credits int) (bool, error) {
	flow.stateMu.Lock()
	defer flow.stateMu.Unlock()
	// The login may have been replaced while the check was in flight.
	state, raw := flow.readConnection(target.directory)
	if !bytes.Equal(raw, target.raw) {
		return false, nil
	}
	now := time.Now().UTC()
	state.ID, state.Credits, state.CreditsCheckedAt = sidecarID, &credits, &now
	if err := flow.writeConnection(target.directory, state); err != nil {
		return false, err
	}
	return true, nil
}
