package policyv2

import (
	"context"
	"errors"
	"time"
)

// driftCheckInterval spaces out the read-only comparison of an applied policy
// with the router.
const driftCheckInterval = 10 * time.Minute

// Drift is the last comparison of an applied policy with the router.
type Drift struct {
	// Differences counts managed objects that no longer match the policy.
	Differences int
	CheckedAt   time.Time
}

// Drift returns the last known comparison for a device. It is empty until the
// first check and after an apply starts.
func (m *Manager) Drift(deviceID string) Drift {
	if m == nil {
		return Drift{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.drift[deviceID]
}

// CheckDrift compares the applied policy with the router without writing to
// it. Plan generation is not reused because its capability probe creates
// temporary rules.
func (m *Manager) CheckDrift(ctx context.Context, deviceID string) error {
	applier := m.ApplierFor(deviceID)
	if applier == nil {
		return errors.New("策略运行时不可用")
	}
	before, err := applier.Repo.GetDeviceState(ctx)
	if err != nil {
		return err
	}
	if !before.Applied() || before.AppliedAt.IsZero() {
		return nil
	}
	desired, err := buildPlanDesired(ctx, applier, applier.Repo, PolicyDomainRouting, nil)
	if err != nil || len(desired.Blockers) > 0 {
		return err
	}
	actual, _, err := ScanManagedForDomain(ctx, applier.Mutation, applier.Repo, desired.Objects, effectiveScanDomain(ctx, applier.Repo, PolicyDomainRouting))
	if err != nil {
		return err
	}
	operations, blockers := DiffDesired(desired.Objects, actual)
	moves, err := planRoutingBlocksFirst(ctx, applier.Mutation, desired.Objects, actual)
	if err != nil {
		return err
	}
	// An edit or an apply that overlapped the reads makes the result meaningless.
	after, err := applier.Repo.GetDeviceState(ctx)
	if err != nil {
		return err
	}
	if after.DesiredRevision != before.DesiredRevision || after.Job.ID != before.Job.ID || after.Job.State != before.Job.State {
		return nil
	}
	m.mu.Lock()
	m.drift[deviceID] = Drift{Differences: len(operations) + len(blockers) + len(moves), CheckedAt: time.Now().UTC()}
	m.mu.Unlock()
	return nil
}
