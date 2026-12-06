package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rosboard/internal/config"
	"rosboard/internal/model"
	"rosboard/internal/store"
)

func TestMonitorManagerHotReloadLifecycle(t *testing.T) {
	ros := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/system/resource":
			_, _ = w.Write([]byte(`{"board-name":"RB5009","version":"7.18","platform":"MikroTik","cpu-load":"5","total-memory":"1073741824","free-memory":"536870912","uptime":"1d"}`))
		case "/rest/interface":
			_, _ = w.Write([]byte(`[{"name":"ether1","type":"ether","running":"true","disabled":"false"}]`))
		case "/rest/ip/address":
			_, _ = w.Write([]byte(`[{"address":"192.168.1.1/24","network":"192.168.1.0","interface":"ether1","actual-interface":"ether1","disabled":"false"}]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer ros.Close()

	cfg := config.Config{
		DataDir:                     t.TempDir(),
		PollIntervalSeconds:         10,
		RealtimePollIntervalSeconds: 1,
		TerminalPollIntervalSeconds: 5,
		SampleRetentionHours:        48,
	}
	storage, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer storage.Close()

	manager, err := NewMonitorManager(cfg, storage, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go manager.Start(ctx)
	// Wait briefly for Start to capture runCtx.
	time.Sleep(30 * time.Millisecond)

	// 1. Hot-add a collecting device: should start immediately without phase delay.
	dev := config.DeviceConfig{
		ID:                "dev-hot",
		Name:              "主路由",
		Enabled:           true,
		MonitoringEnabled: config.BoolPtr(true),
		SortOrder:         1,
		RouterOS:          config.RouterOSConfig{BaseURL: ros.URL, Username: "admin", Password: "secret"},
	}
	cfg.Devices = []config.DeviceConfig{dev}
	if err := manager.ReconcileDevice(cfg, dev); err != nil {
		t.Fatalf("ReconcileDevice(add): %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var firstMon *Monitor
	for time.Now().Before(deadline) {
		mon, mErr := manager.Monitor("dev-hot")
		if mErr == nil && !mon.Snapshot().Overview.UpdatedAt.IsZero() {
			firstMon = mon
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if firstMon == nil {
		t.Fatal("hot-added device did not complete initial poll within 3s")
	}

	// 2. Rename-only update keeps the exact same Monitor instance untouched.
	dev.Name = "主路由-新名"
	cfg.Devices[0] = dev
	if err := manager.ReconcileDevice(cfg, dev); err != nil {
		t.Fatalf("ReconcileDevice(rename): %v", err)
	}
	sameMon, err := manager.Monitor("dev-hot")
	if err != nil || sameMon != firstMon {
		t.Fatalf("rename unexpectedly recreated monitor: err=%v same=%v", err, sameMon == firstMon)
	}

	// 3. ReloadCollection preserves warm snapshot while applying new intervals.
	cfg.PollIntervalSeconds = 15
	if err := manager.ReloadCollection(cfg); err != nil {
		t.Fatalf("ReloadCollection: %v", err)
	}
	reloadedMon, err := manager.Monitor("dev-hot")
	if err != nil {
		t.Fatalf("monitor missing after ReloadCollection: %v", err)
	}
	if reloadedMon.Snapshot().Overview.UpdatedAt.IsZero() {
		t.Fatal("ReloadCollection lost warm snapshot")
	}

	// 4. Switch to management-only stops Monitor immediately, clears Healthy, and moves to ManagedOnlyDevices.
	dev.MonitoringEnabled = config.BoolPtr(false)
	cfg.Devices[0] = dev
	if err := manager.ReconcileDevice(cfg, dev); err != nil {
		t.Fatalf("ReconcileDevice(management-only): %v", err)
	}
	if _, err := manager.Monitor("dev-hot"); err != ErrDeviceUnavailable {
		t.Fatalf("expected ErrDeviceUnavailable after switching to management-only, got %v", err)
	}
	statuses := manager.Statuses(false, cfg.Devices)
	if len(statuses) != 1 || statuses[0].Healthy {
		t.Fatalf("expected Healthy=false after switching to management-only, got %+v", statuses)
	}
	fleet := manager.FleetOverview(time.Now(), cfg.Devices)
	if len(fleet.Devices) != 0 || len(fleet.ManagedOnlyDevices) != 1 || fleet.ManagedOnlyDevices[0].ID != "dev-hot" {
		t.Fatalf("unexpected fleet after switching to management-only: %+v", fleet)
	}

	// 4b. Concurrent rename ReconcileDevice + status/access reads must be race-free.
	var raceWG sync.WaitGroup
	raceWG.Add(2)
	go func() {
		defer raceWG.Done()
		for i := 0; i < 40; i++ {
			renamed := dev
			if i%2 == 0 {
				renamed.Name = "名称A"
			} else {
				renamed.Name = "名称B"
			}
			_ = manager.ReconcileDevice(cfg, renamed)
		}
	}()
	go func() {
		defer raceWG.Done()
		for i := 0; i < 40; i++ {
			_ = manager.RecognitionStatus("dev-hot")
			_ = manager.MosDNSStatus("dev-hot")
		}
	}()
	raceWG.Wait()

	// 4c. Switching back to collecting on a now-offline router must clear Healthy when startMonitor fails.
	ros.Close()
	dev.MonitoringEnabled = config.BoolPtr(true)
	cfg.Devices[0] = dev
	if err := manager.ReconcileDevice(cfg, dev); err != nil {
		t.Fatalf("ReconcileDevice(offline collecting): %v", err)
	}
	failDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(failDeadline) {
		st := manager.Statuses(false, cfg.Devices)
		if len(st) == 1 && st[0].Error != "" {
			if st[0].Healthy {
				t.Fatalf("expected Healthy=false when hot-reloaded monitor fails to start, got %+v", st[0])
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 5. RemoveDevice cleans up item completely.
	manager.RemoveDevice("dev-hot")
	if _, err := manager.Monitor("dev-hot"); err != ErrDeviceNotFound {
		t.Fatalf("expected ErrDeviceNotFound after RemoveDevice, got %v", err)
	}
}

func TestMonitorTerminalDetailAndMetadataUpdateAreRaceFree(t *testing.T) {
	storage, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer storage.Close()

	deviceStore := storage.ForDevice("dev-race")
	now := time.Now().UTC()
	if err := deviceStore.UpsertTerminal(context.Background(), "mac:aa", "AA:BB:CC:DD:EE:FF", "Phone", now); err != nil {
		t.Fatalf("UpsertTerminal: %v", err)
	}

	mon := NewMonitor(config.Config{PollIntervalSeconds: 10, RealtimePollIntervalSeconds: 1, TerminalPollIntervalSeconds: 5}, nil, deviceStore, nil)
	mon.mu.Lock()
	mon.snapshot.Terminals = []model.Terminal{{ID: "mac:aa", AutoName: "Phone", DisplayName: "Phone", IPv4: []string{"192.168.1.10"}}}
	mon.terminalDetails = map[string]model.TerminalDetail{
		"mac:aa": {
			Terminal: mon.snapshot.Terminals[0],
			FamilySummaries: map[string]model.Terminal{
				"ipv4": mon.snapshot.Terminals[0],
			},
			FamilyFlows: map[string][]model.TerminalFlowCategory{
				"ipv4": {{Name: "web", CurrentDownloadBps: 100}},
			},
		},
	}
	mon.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			detail, ok := mon.TerminalDetail("mac:aa")
			if !ok {
				continue
			}
			for _, summary := range detail.FamilySummaries {
				_ = summary.DisplayName
			}
			for _, flows := range detail.FamilyFlows {
				_ = len(flows)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			name := "自定义A"
			if i%2 == 1 {
				name = "自定义B"
			}
			detail, err := mon.UpdateTerminalMetadata(context.Background(), "mac:aa", name)
			if err != nil {
				t.Errorf("UpdateTerminalMetadata: %v", err)
				return
			}
			for _, summary := range detail.FamilySummaries {
				_ = summary.DisplayName
			}
		}
	}()
	wg.Wait()
}

func TestReconcileDeviceRetriesFailedMonitorEvenWhenConfigUnchanged(t *testing.T) {
	storage, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer storage.Close()

	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/system/resource":
			_, _ = w.Write([]byte(`{"uptime":"1h","version":"7.22.3","board-name":"CHR","platform":"MikroTik","cpu-load":"5","free-memory":"100","total-memory":"200"}`))
		case "/rest/system/identity":
			_, _ = w.Write([]byte(`{"name":"recovered-router"}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer server.Close()

	device := config.DeviceConfig{
		ID:                "dev-retry",
		Name:              "Retry Router",
		Enabled:           true,
		MonitoringEnabled: config.BoolPtr(true),
		RouterOS:          config.RouterOSConfig{BaseURL: server.URL, Username: "admin", Password: "secret"},
	}
	cfg := config.Config{
		DataDir:                     t.TempDir(),
		PollIntervalSeconds:         30,
		RealtimePollIntervalSeconds: 5,
		TerminalPollIntervalSeconds: 10,
		SampleRetentionHours:        24,
		Devices:                     []config.DeviceConfig{device},
	}

	manager, err := NewMonitorManager(cfg, storage, nil)
	if err != nil {
		t.Fatalf("NewMonitorManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager.Start(ctx)

	statuses := manager.Statuses(false, cfg.Devices)
	if len(statuses) != 1 || statuses[0].Healthy || statuses[0].Error == "" {
		t.Fatalf("expected initial failed monitor status, got %+v", statuses)
	}

	// Router recovers; user clicks Save (only renaming, runtime fields unchanged).
	// ReconcileDevice must NOT short-circuit and leave the monitor stuck in 30s backoff.
	fail.Store(false)
	device.Name = "Retry Router Renamed"
	cfg.Devices = []config.DeviceConfig{device}
	if err := manager.ReconcileDevice(cfg, device); err != nil {
		t.Fatalf("ReconcileDevice: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur := manager.Statuses(false, cfg.Devices)
		if len(cur) == 1 && cur[0].Healthy && cur[0].Error == "" {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("expected failed monitor to reconnect immediately on ReconcileDevice, got %+v", manager.Statuses(false, cfg.Devices))
}
