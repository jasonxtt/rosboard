package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"rosboard/internal/config"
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

	// 4. Switch to management-only stops Monitor immediately and moves to ManagedOnlyDevices.
	dev.MonitoringEnabled = config.BoolPtr(false)
	cfg.Devices[0] = dev
	if err := manager.ReconcileDevice(cfg, dev); err != nil {
		t.Fatalf("ReconcileDevice(management-only): %v", err)
	}
	if _, err := manager.Monitor("dev-hot"); err != ErrDeviceUnavailable {
		t.Fatalf("expected ErrDeviceUnavailable after switching to management-only, got %v", err)
	}
	fleet := manager.FleetOverview(time.Now(), cfg.Devices)
	if len(fleet.Devices) != 0 || len(fleet.ManagedOnlyDevices) != 1 || fleet.ManagedOnlyDevices[0].ID != "dev-hot" {
		t.Fatalf("unexpected fleet after switching to management-only: %+v", fleet)
	}

	// 5. RemoveDevice cleans up item completely.
	manager.RemoveDevice("dev-hot")
	if _, err := manager.Monitor("dev-hot"); err != ErrDeviceNotFound {
		t.Fatalf("expected ErrDeviceNotFound after RemoveDevice, got %v", err)
	}
}
