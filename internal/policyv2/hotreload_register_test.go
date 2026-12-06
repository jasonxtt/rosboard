package policyv2

import (
	"context"
	"testing"
	"time"

	"rosboard/internal/routeros"
)

type stubHotReloadRepo struct {
	Repository
	state DeviceState
	saved []ApplyJob
}

func (r *stubHotReloadRepo) GetDeviceState(context.Context) (DeviceState, error) {
	return r.state, nil
}

func (r *stubHotReloadRepo) SaveApplyJob(_ context.Context, job ApplyJob) error {
	r.state.Job = job
	r.saved = append(r.saved, job)
	return nil
}

type stubNoopReader struct{}

func (stubNoopReader) PolicyList(context.Context, routeros.ReadMenu, []string) ([]routeros.RouterOSObject, error) {
	return nil, nil
}

type stubNoopMutation struct {
	PolicyMutation
}

func TestRegisterApplierHotReloadPreservesActiveJobAndEvictsDevicePlans(t *testing.T) {
	manager := NewManager(nil)

	// 1. Cold startup registration recovers stale non-terminal job from a prior crash.
	coldRepo := &stubHotReloadRepo{
		state: DeviceState{Job: ApplyJob{ID: "stale-job", State: "running", Phase: "applying", CreatedAt: time.Now().UTC()}},
	}
	applier := &Applier{Reader: stubNoopReader{}, Mutation: stubNoopMutation{}, Repo: coldRepo}
	if err := manager.RegisterApplier("dev-1", applier); err != nil {
		t.Fatalf("initial RegisterApplier: %v", err)
	}
	if coldRepo.state.Job.State != "failed" {
		t.Fatalf("expected cold startup to mark stale job failed, got %q", coldRepo.state.Job.State)
	}

	// 2. Seed cached plans keyed by planID for dev-1 and dev-2, plus an active running job on dev-1.
	activeJob := ApplyJob{ID: "live-job", State: "running", Phase: "applying", CreatedAt: time.Now().UTC()}
	coldRepo.state.Job = activeJob
	coldRepo.saved = nil
	manager.mu.Lock()
	manager.plans["plan-dev-1-a"] = cachedPlan{Plan: Plan{PlanID: "plan-dev-1-a", DeviceID: "dev-1"}}
	manager.plans["plan-dev-1-b"] = cachedPlan{Plan: Plan{PlanID: "plan-dev-1-b", DeviceID: "dev-1"}}
	manager.plans["plan-dev-2-a"] = cachedPlan{Plan: Plan{PlanID: "plan-dev-2-a", DeviceID: "dev-2"}}
	manager.mu.Unlock()

	// Hot-reload re-registers dev-1: must evict dev-1 plans (leaving dev-2 intact) and NOT clobber live-job.
	if err := manager.RegisterApplier("dev-1", applier); err != nil {
		t.Fatalf("hot RegisterApplier: %v", err)
	}
	if coldRepo.state.Job.State != "running" || len(coldRepo.saved) != 0 {
		t.Fatalf("hot RegisterApplier clobbered active job: state=%+v saved=%+v", coldRepo.state.Job, coldRepo.saved)
	}
	manager.mu.RLock()
	_, has1A := manager.plans["plan-dev-1-a"]
	_, has1B := manager.plans["plan-dev-1-b"]
	_, has2A := manager.plans["plan-dev-2-a"]
	manager.mu.RUnlock()
	if has1A || has1B || !has2A {
		t.Fatalf("expected dev-1 plans evicted and dev-2 preserved: has1A=%v has1B=%v has2A=%v", has1A, has1B, has2A)
	}

	// 3. UnregisterApplier also evicts plans keyed by planID.
	manager.UnregisterApplier("dev-2")
	manager.mu.RLock()
	_, has2AAfter := manager.plans["plan-dev-2-a"]
	manager.mu.RUnlock()
	if has2AAfter {
		t.Fatal("expected UnregisterApplier to evict dev-2 plan")
	}

	// 4. Even on first-time registration, if write gate is held, do not clobber job.
	release, acquired := manager.WriteGate().TryAcquire("dev-gated")
	if !acquired {
		t.Fatal("expected to acquire write gate")
	}
	defer release()
	gatedRepo := &stubHotReloadRepo{
		state: DeviceState{Job: ApplyJob{ID: "gated-job", State: "running", Phase: "applying", CreatedAt: time.Now().UTC()}},
	}
	if err := manager.RegisterApplier("dev-gated", &Applier{Reader: stubNoopReader{}, Mutation: stubNoopMutation{}, Repo: gatedRepo}); err != nil {
		t.Fatalf("RegisterApplier(dev-gated): %v", err)
	}
	if gatedRepo.state.Job.State != "running" {
		t.Fatalf("RegisterApplier clobbered job while write gate held: %+v", gatedRepo.state.Job)
	}
}
