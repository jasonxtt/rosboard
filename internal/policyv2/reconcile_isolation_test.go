package policyv2

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/routeros"
)

type isolationPolicyRepo struct {
	Repository
	deviceID        string
	sources         []Source
	listSourcesErr  error
	saveRefreshErr  error
	savedSourceIDs  []string
	listEgressesErr error
}

func (r *isolationPolicyRepo) DeviceID() string { return r.deviceID }

func (r *isolationPolicyRepo) ManagerInstanceID(context.Context) (string, error) {
	return "mgr-1", nil
}

func (r *isolationPolicyRepo) GetDeviceState(context.Context) (DeviceState, error) {
	return DeviceState{DeviceID: r.deviceID, DesiredRevision: 1, AppliedRevision: 1}, nil
}

func (r *isolationPolicyRepo) ListEgresses(context.Context) ([]Egress, error) {
	if r.listEgressesErr != nil {
		return nil, r.listEgressesErr
	}
	return nil, nil
}

func (r *isolationPolicyRepo) ListSources(context.Context, string) ([]Source, error) {
	if r.listSourcesErr != nil {
		return nil, r.listSourcesErr
	}
	return r.sources, nil
}

func (r *isolationPolicyRepo) SaveSourceRefresh(_ context.Context, source Source, _ SourceRefresh, _ time.Time) error {
	if r.saveRefreshErr != nil {
		return r.saveRefreshErr
	}
	r.savedSourceIDs = append(r.savedSourceIDs, source.ID)
	return nil
}

func (r *isolationPolicyRepo) ListSourceRules(context.Context, string, RuleQuery) ([]SourceRule, bool, error) {
	return nil, false, nil
}

type isolationAccessRepo struct {
	accesscontrol.Repository
	stateCalls int
	state      accesscontrol.State
}

func (r *isolationAccessRepo) ListRules(context.Context) ([]accesscontrol.AccessRule, error) {
	return nil, nil
}

func (r *isolationAccessRepo) ListMembers(context.Context) ([]accesscontrol.RuleMember, error) {
	return nil, nil
}

func (r *isolationAccessRepo) GetState(context.Context) (accesscontrol.State, error) {
	r.stateCalls++
	return r.state, nil
}

type isolationReader struct {
	calls int
	err   error
}

func (r *isolationReader) PolicyList(context.Context, routeros.ReadMenu, []string) ([]routeros.RouterOSObject, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return nil, nil
}

type isolationMutation struct {
	moveRecorder
	listCalls int
	listErr   error
}

func (m *isolationMutation) List(_ context.Context, _ routeros.MutationMenu, _ routeros.MutationQuery) ([]routeros.RouterOSObject, error) {
	m.listCalls++
	if m.listErr != nil {
		return nil, m.listErr
	}
	return nil, nil
}

func TestReconcileAccessIsolatesPerDeviceErrors(t *testing.T) {
	var logBuf bytes.Buffer
	manager := NewManager(log.New(&logBuf, "", 0))

	errDev1 := errors.New("dev-1 routeros unreachable")
	mutation1 := &isolationMutation{listErr: errDev1}
	access1 := &isolationAccessRepo{state: accesscontrol.State{DesiredRevision: 1, AppliedRevision: 1}}
	if err := manager.RegisterApplier("dev-1", &Applier{
		Reader:   &isolationReader{},
		Mutation: mutation1,
		Repo:     &isolationPolicyRepo{deviceID: "dev-1"},
		Access:   access1,
	}); err != nil {
		t.Fatalf("register dev-1: %v", err)
	}

	mutation2 := &isolationMutation{}
	access2 := &isolationAccessRepo{state: accesscontrol.State{DesiredRevision: 2, AppliedRevision: 2}}
	if err := manager.RegisterApplier("dev-2", &Applier{
		Reader:   &isolationReader{},
		Mutation: mutation2,
		Repo:     &isolationPolicyRepo{deviceID: "dev-2"},
		Access:   access2,
	}); err != nil {
		t.Fatalf("register dev-2: %v", err)
	}

	err := manager.ReconcileAccess(context.Background())
	if !errors.Is(err, errDev1) {
		t.Fatalf("ReconcileAccess err = %v, want joined error wrapping %v", err, errDev1)
	}
	if mutation2.listCalls == 0 || access2.stateCalls == 0 {
		t.Fatalf("dev-2 was starved by dev-1 error: mutation2.listCalls=%d access2.stateCalls=%d", mutation2.listCalls, access2.stateCalls)
	}
	if !strings.Contains(logBuf.String(), "dev-1") {
		t.Fatalf("expected dev-1 error to be logged, got %q", logBuf.String())
	}
}

func TestRefreshDueIsolatesPerDeviceErrors(t *testing.T) {
	var logBuf bytes.Buffer
	manager := NewManager(log.New(&logBuf, "", 0))

	now := time.Now().UTC()
	errDev1 := errors.New("dev-1 sqlite locked")
	repo1 := &isolationPolicyRepo{deviceID: "dev-1", listSourcesErr: errDev1}
	if err := manager.RegisterApplier("dev-1", &Applier{
		Reader:   &isolationReader{},
		Mutation: &moveRecorder{},
		Repo:     repo1,
		Refresh: func(context.Context, Source) (SourceRefresh, error) {
			t.Fatal("dev-1 refresh should not be called when ListSources fails")
			return SourceRefresh{}, nil
		},
	}); err != nil {
		t.Fatalf("register dev-1: %v", err)
	}

	var dev2Refreshed int
	repo2 := &isolationPolicyRepo{
		deviceID: "dev-2",
		sources: []Source{
			{
				ID:        "src-2",
				Name:      "List 2",
				Type:      TargetSourceTypeURL,
				Schedule:  "24h",
				NextRunAt: now.Add(-time.Minute),
			},
		},
	}
	if err := manager.RegisterApplier("dev-2", &Applier{
		Reader:   &isolationReader{},
		Mutation: &moveRecorder{},
		Repo:     repo2,
		Refresh: func(_ context.Context, source Source) (SourceRefresh, error) {
			dev2Refreshed++
			return SourceRefresh{
				Version: &SourceVersion{ID: "ver-2", SourceID: source.ID, State: "ready", CreatedAt: now},
			}, nil
		},
	}); err != nil {
		t.Fatalf("register dev-2: %v", err)
	}

	err := manager.RefreshDue(context.Background(), now)
	if !errors.Is(err, errDev1) {
		t.Fatalf("RefreshDue err = %v, want joined error wrapping %v", err, errDev1)
	}
	if dev2Refreshed != 1 || len(repo2.savedSourceIDs) != 1 || repo2.savedSourceIDs[0] != "src-2" {
		t.Fatalf("dev-2 was starved by dev-1 error: refreshed=%d saved=%v", dev2Refreshed, repo2.savedSourceIDs)
	}
	if !strings.Contains(logBuf.String(), "dev-1") {
		t.Fatalf("expected dev-1 error to be logged, got %q", logBuf.String())
	}
}
