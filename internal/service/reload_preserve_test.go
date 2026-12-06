package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"rosboard/internal/config"
	"rosboard/internal/store"
)

func TestReloadCollectionPreservesTerminalDetailAndMosDNS(t *testing.T) {
	var blockROS atomic.Bool
	releaseROS := make(chan struct{})
	ros := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockROS.Load() {
			select {
			case <-releaseROS:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/system/resource":
			_, _ = w.Write([]byte(`{"board-name":"RB5009","version":"7.18","platform":"MikroTik","cpu-load":"5","total-memory":"1073741824","free-memory":"536870912","uptime":"1d"}`))
		case "/rest/interface":
			_, _ = w.Write([]byte(`[{"name":"bridge","type":"bridge","running":"true","disabled":"false"},{"name":"ether1","type":"ether","running":"true","disabled":"false"}]`))
		case "/rest/ip/address":
			_, _ = w.Write([]byte(`[{"address":"192.168.88.1/24","network":"192.168.88.0","interface":"bridge","actual-interface":"bridge","disabled":"false"}]`))
		case "/rest/interface/list":
			_, _ = w.Write([]byte(`[{"name":"LAN"},{"name":"WAN"}]`))
		case "/rest/interface/list/member":
			_, _ = w.Write([]byte(`[{"list":"LAN","interface":"bridge","disabled":"false"},{"list":"WAN","interface":"ether1","disabled":"false"}]`))
		case "/rest/ip/dhcp-server":
			_, _ = w.Write([]byte(`[{"name":"dhcp1","interface":"bridge","disabled":"false"}]`))
		case "/rest/ip/dhcp-server/lease":
			_, _ = w.Write([]byte(`[{"address":"192.168.88.10","mac-address":"AA:BB:CC:DD:EE:01","host-name":"studio-mac","status":"bound"}]`))
		case "/rest/ip/arp":
			_, _ = w.Write([]byte(`[{"address":"192.168.88.10","mac-address":"AA:BB:CC:DD:EE:01","interface":"bridge","status":"reachable"}]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer func() {
		close(releaseROS)
		ros.Close()
	}()

	var mosDNSHits atomic.Int64
	mosdnsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mosDNSHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pagination":{"total_items":0,"total_pages":1,"current_page":1,"items_per_page":200},"logs":[]}`))
	}))
	defer mosdnsServer.Close()

	device := config.DeviceConfig{
		ID:                "dev-preserve",
		Name:              "Main ROS",
		Enabled:           true,
		MonitoringEnabled: config.BoolPtr(true),
		SortOrder:         1,
		RouterOS:          config.RouterOSConfig{BaseURL: ros.URL, Username: "admin", Password: "secret"},
		MosDNS: config.MosDNSConfig{
			Enabled:             true,
			BaseURL:             mosdnsServer.URL,
			SyncIntervalMinutes: 60,
			MatchWindowMinutes:  5,
		},
	}
	cfg := config.Config{
		DataDir:                     t.TempDir(),
		PollIntervalSeconds:         10,
		RealtimePollIntervalSeconds: 1,
		TerminalPollIntervalSeconds: 5,
		SampleRetentionHours:        48,
		Devices:                     []config.DeviceConfig{device},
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
	manager.Start(ctx)

	firstMon, err := manager.Monitor(device.ID)
	if err != nil {
		t.Fatalf("initial Monitor: %v", err)
	}
	snap := firstMon.Snapshot()
	var termID string
	for _, term := range snap.Terminals {
		if term.DisplayName == "studio-mac" {
			termID = term.ID
			break
		}
	}
	if termID == "" {
		t.Fatalf("expected studio-mac terminal after initial poll, got %+v", snap.Terminals)
	}
	if detail, ok := firstMon.TerminalDetail(termID); !ok || detail.Terminal.DisplayName != "studio-mac" {
		t.Fatalf("expected initial TerminalDetail for %q, got ok=%v detail=%+v", termID, ok, detail)
	}

	// Wait briefly for initial MosDNS sync to complete.
	mosDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(mosDeadline) && mosDNSHits.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if mosDNSHits.Load() == 0 {
		t.Fatal("expected initial MosDNS sync hit after Start")
	}

	manager.mu.RLock()
	initialMosDNS := manager.items[device.ID].mosdns
	manager.mu.RUnlock()
	if initialMosDNS == nil {
		t.Fatal("expected initialized MosDNS synchronizer")
	}
	hitsBeforeReload := mosDNSHits.Load()

	// Pause RouterOS responses so the newly created monitor cannot finish its first
	// fresh poll yet; TerminalDetail MUST still be immediately served via SeedFrom.
	blockROS.Store(true)
	cfg.PollIntervalSeconds = 20
	if err := manager.ReloadCollection(cfg); err != nil {
		t.Fatalf("ReloadCollection (poll interval only): %v", err)
	}

	reloadedMon, err := manager.Monitor(device.ID)
	if err != nil {
		t.Fatalf("Monitor after ReloadCollection: %v", err)
	}
	if reloadedMon == firstMon {
		t.Fatal("expected ReloadCollection to create a new Monitor instance with updated poll intervals")
	}
	detail, ok := reloadedMon.TerminalDetail(termID)
	if !ok {
		t.Fatalf("TerminalDetail(%q) transiently 404'd immediately after ReloadCollection", termID)
	}
	if detail.Terminal.DisplayName != "studio-mac" {
		t.Fatalf("unexpected TerminalDetail after ReloadCollection: %+v", detail.Terminal)
	}
	if reloadedMon.Snapshot().Overview.UpdatedAt.IsZero() {
		t.Fatal("expected warm snapshot UpdatedAt to be preserved after ReloadCollection")
	}

	// Poll-interval-only reload must keep the existing MosDNS synchronizer untouched.
	manager.mu.RLock()
	afterIntervalMosDNS := manager.items[device.ID].mosdns
	manager.mu.RUnlock()
	if afterIntervalMosDNS != initialMosDNS {
		t.Fatal("ReloadCollection unexpectedly rebuilt MosDNSSynchronizer when SampleRetentionHours was unchanged")
	}
	time.Sleep(60 * time.Millisecond)
	if got := mosDNSHits.Load(); got != hitsBeforeReload {
		t.Fatalf("unexpected extra MosDNS sync after poll-interval-only ReloadCollection: hits %d -> %d", hitsBeforeReload, got)
	}

	// Changing SampleRetentionHours MUST rebuild MosDNSSynchronizer cleanly.
	cfg.SampleRetentionHours = 72
	if err := manager.ReloadCollection(cfg); err != nil {
		t.Fatalf("ReloadCollection (retention changed): %v", err)
	}
	manager.mu.RLock()
	afterRetentionMosDNS := manager.items[device.ID].mosdns
	afterRetentionHours := manager.items[device.ID].mosdnsRetentionHours
	manager.mu.RUnlock()
	if afterRetentionMosDNS == nil || afterRetentionMosDNS == initialMosDNS {
		t.Fatal("expected ReloadCollection to rebuild MosDNSSynchronizer when SampleRetentionHours changed")
	}
	if afterRetentionHours != 72 {
		t.Fatalf("expected mosdnsRetentionHours=72, got %d", afterRetentionHours)
	}
	// TerminalDetail must still survive consecutive hot-reloads while ROS is blocked.
	afterRetentionMon, err := manager.Monitor(device.ID)
	if err != nil {
		t.Fatalf("Monitor after second ReloadCollection: %v", err)
	}
	if _, ok := afterRetentionMon.TerminalDetail(termID); !ok {
		t.Fatalf("TerminalDetail(%q) lost across second ReloadCollection", termID)
	}

	// ReconcileDevice (e.g. toggling ProtocolAnalysis on same BaseURL) also preserves TerminalDetail.
	device.ProtocolAnalysis = true
	cfg.Devices[0] = device
	if err := manager.ReconcileDevice(cfg, device); err != nil {
		t.Fatalf("ReconcileDevice: %v", err)
	}
	reconciledMon, err := manager.Monitor(device.ID)
	if err != nil {
		t.Fatalf("Monitor after ReconcileDevice: %v", err)
	}
	if _, ok := reconciledMon.TerminalDetail(termID); !ok {
		t.Fatalf("TerminalDetail(%q) lost after ReconcileDevice", termID)
	}

	// Clean removal cancels both monitor and MosDNS contexts without races.
	manager.RemoveDevice(device.ID)
	if _, err := manager.Monitor(device.ID); err != ErrDeviceNotFound {
		t.Fatalf("expected ErrDeviceNotFound after RemoveDevice, got %v", err)
	}
}
