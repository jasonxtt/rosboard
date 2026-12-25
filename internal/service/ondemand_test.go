package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/config"
	"rosboard/internal/routeros"
	"rosboard/internal/store"
)

func TestDiscoverTerminalsAndScopeOnDemand(t *testing.T) {
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/interface":
			_, _ = w.Write([]byte(`[{"name":"bridge","type":"bridge","running":"true","disabled":"false"},{"name":"ether1","type":"ether","running":"true","disabled":"false"}]`))
		case "/rest/ip/address":
			_, _ = w.Write([]byte(`[{"address":"192.168.88.1/24","network":"192.168.88.0","interface":"bridge","actual-interface":"bridge","disabled":"false"}]`))
		case "/rest/ipv6/address":
			_, _ = w.Write([]byte(`[]`))
		case "/rest/interface/list":
			_, _ = w.Write([]byte(`[{"name":"LAN"},{"name":"WAN"}]`))
		case "/rest/interface/list/member":
			_, _ = w.Write([]byte(`[{"list":"LAN","interface":"bridge","disabled":"false"},{"list":"WAN","interface":"ether1","disabled":"false"}]`))
		case "/rest/ip/dhcp-server":
			_, _ = w.Write([]byte(`[{"name":"dhcp1","interface":"bridge","disabled":"false"}]`))
		case "/rest/ip/dhcp-server/lease":
			_, _ = w.Write([]byte(`[
				{"address":"192.168.88.10","mac-address":"AA:BB:CC:DD:EE:01","host-name":"macbook","status":"bound"},
				{"address":"192.168.88.99","mac-address":"AA:BB:CC:DD:EE:99","host-name":"waiting","status":"waiting"}
			]`))
		case "/rest/ip/arp":
			_, _ = w.Write([]byte(`[
				{"address":"192.168.88.10","mac-address":"aa:bb:cc:dd:ee:01","interface":"bridge","status":"reachable"},
				{"address":"192.168.88.20","mac-address":"AA:BB:CC:DD:EE:02","interface":"bridge","status":"reachable"},
				{"address":"192.168.88.1","mac-address":"AA:BB:CC:DD:EE:FF","interface":"bridge","status":"permanent"}
			]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer server.Close()

	cfg := config.Config{
		DataDir: t.TempDir(),
		Devices: []config.DeviceConfig{
			{
				ID:                "managed-only",
				Name:              "Branch ROS",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(false),
				SortOrder:         1,
				RouterOS: config.RouterOSConfig{
					BaseURL:  server.URL,
					Username: "admin",
					Password: "secret",
				},
			},
		},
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
	if _, err := manager.Monitor("managed-only"); err != ErrDeviceUnavailable {
		t.Fatalf("expected ErrDeviceUnavailable for management-only device, got %v", err)
	}

	// Fleet overview excludes management-only device from online/offline/alert
	// counters and places it into ManagedOnlyDevices.
	fleet := manager.FleetOverview(time.Now(), cfg.Devices)
	if fleet.TotalDevices != 0 || fleet.OfflineDevices != 0 || fleet.AlertDevices != 0 {
		t.Fatalf("unexpected monitored fleet counts: %+v", fleet)
	}
	if len(fleet.ManagedOnlyDevices) != 1 || fleet.ManagedOnlyDevices[0].ID != "managed-only" {
		t.Fatalf("expected 1 managed-only device in fleet, got %+v", fleet.ManagedOnlyDevices)
	}

	// On-demand terminal & scope resolution populates terminals and LAN scope,
	// excluding the router's own address and unbound leases, and caches within TTL.
	terminals := manager.AccessTerminals("managed-only")
	if len(terminals) != 2 {
		t.Fatalf("expected 2 discovered terminals, got %+v", terminals)
	}
	if terminals[0].DisplayName != "192.168.88.20" || terminals[1].DisplayName != "macbook" {
		t.Fatalf("unexpected discovered terminals: %+v", terminals)
	}
	hitsAfterFirst := hits.Load()
	if hitsAfterFirst == 0 {
		t.Fatal("expected RouterOS REST queries on first on-demand discovery")
	}

	scope := manager.AccessScope("managed-only")
	if got := hits.Load(); got != hitsAfterFirst {
		t.Fatalf("expected second call within TTL to use cache, hits went %d -> %d", hitsAfterFirst, got)
	}
	if len(scope.Prefixes) == 0 || len(scope.LocalInterfaces) == 0 {
		t.Fatalf("expected non-empty LAN scope, got %+v", scope)
	}
	foundBridge := false
	for _, iface := range scope.LocalInterfaces {
		if iface == "bridge" {
			foundBridge = true
		}
	}
	if !foundBridge {
		t.Fatalf("expected bridge in LocalInterfaces, got %+v", scope.LocalInterfaces)
	}

	// Direct DiscoverTerminalsAndScope helper also handles nil client safely.
	emptyTerms, emptyScope, err := DiscoverTerminalsAndScope(context.Background(), config.RouterOSConfig{}, (*routeros.Client)(nil))
	if err == nil || len(emptyTerms) != 0 || len(emptyScope.Prefixes) != 0 {
		t.Fatalf("expected error and empty result for nil client, got err=%v terms=%+v scope=%+v", err, emptyTerms, emptyScope)
	}
}

func newOnDemandTestHandler(t *testing.T, onRequest func(r *http.Request) bool) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onRequest != nil && !onRequest(r) {
			http.Error(w, `{"message":"router temporarily unavailable"}`, http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/interface":
			_, _ = w.Write([]byte(`[{"name":"bridge","type":"bridge","running":"true","disabled":"false"}]`))
		case "/rest/ip/address":
			_, _ = w.Write([]byte(`[{"address":"192.168.88.1/24","network":"192.168.88.0","interface":"bridge","actual-interface":"bridge","disabled":"false"}]`))
		case "/rest/interface/list":
			_, _ = w.Write([]byte(`[{"name":"LAN"}]`))
		case "/rest/interface/list/member":
			_, _ = w.Write([]byte(`[{"list":"LAN","interface":"bridge","disabled":"false"}]`))
		case "/rest/ip/dhcp-server":
			_, _ = w.Write([]byte(`[{"name":"dhcp1","interface":"bridge","disabled":"false"}]`))
		case "/rest/ip/dhcp-server/lease":
			_, _ = w.Write([]byte(`[{"address":"192.168.88.10","mac-address":"AA:BB:CC:DD:EE:01","host-name":"macbook","status":"bound"}]`))
		case "/rest/ip/arp":
			_, _ = w.Write([]byte(`[{"address":"192.168.88.10","mac-address":"AA:BB:CC:DD:EE:01","interface":"bridge","status":"reachable"}]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	})
}

func TestOnDemandLockIsolationSlowDeviceDoesNotBlockFastDeviceOrInvalidate(t *testing.T) {
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var slowStartOnce sync.Once
	slowServer := httptest.NewServer(newOnDemandTestHandler(t, func(r *http.Request) bool {
		if r.URL.Path == "/rest/interface" {
			slowStartOnce.Do(func() { close(slowStarted) })
			<-releaseSlow
		}
		return true
	}))
	defer slowServer.Close()

	fastServer := httptest.NewServer(newOnDemandTestHandler(t, nil))
	defer fastServer.Close()

	cfg := config.Config{
		DataDir: t.TempDir(),
		Devices: []config.DeviceConfig{
			{
				ID:                "slow-dev",
				Name:              "Slow Device",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(false),
				RouterOS:          config.RouterOSConfig{BaseURL: slowServer.URL, Username: "admin", Password: "secret"},
			},
			{
				ID:                "fast-dev",
				Name:              "Fast Device",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(false),
				RouterOS:          config.RouterOSConfig{BaseURL: fastServer.URL, Username: "admin", Password: "secret"},
			},
		},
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

	slowDone := make(chan []accesscontrol.Terminal, 1)
	go func() {
		slowDone <- manager.AccessTerminals("slow-dev")
	}()

	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow device discovery did not start in time")
	}

	// While slow-dev is blocked in network I/O, fast-dev and invalidateOnDemand must proceed immediately.
	fastDone := make(chan []accesscontrol.Terminal, 1)
	go func() {
		fastDone <- manager.AccessTerminals("fast-dev")
	}()
	select {
	case terms := <-fastDone:
		if len(terms) != 1 || terms[0].DisplayName != "macbook" {
			t.Fatalf("unexpected fast-dev terminals: %+v", terms)
		}
	case <-time.After(2 * time.Second):
		close(releaseSlow)
		t.Fatal("fast-dev was blocked by slow-dev on-demand discovery")
	}

	invalidateDone := make(chan struct{})
	go func() {
		manager.invalidateOnDemand("fast-dev")
		close(invalidateDone)
	}()
	select {
	case <-invalidateDone:
	case <-time.After(1 * time.Second):
		close(releaseSlow)
		t.Fatal("invalidateOnDemand was blocked by slow-dev on-demand discovery")
	}

	close(releaseSlow)
	select {
	case terms := <-slowDone:
		if len(terms) != 1 || terms[0].DisplayName != "macbook" {
			t.Fatalf("unexpected slow-dev terminals: %+v", terms)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow-dev did not finish after release")
	}
}

func TestOnDemandDoesNotNegativeCacheFailures(t *testing.T) {
	var healthy atomic.Bool
	var ifaceCalls atomic.Int64
	server := httptest.NewServer(newOnDemandTestHandler(t, func(r *http.Request) bool {
		if r.URL.Path == "/rest/interface" {
			ifaceCalls.Add(1)
		}
		return healthy.Load()
	}))
	defer server.Close()

	cfg := config.Config{
		DataDir: t.TempDir(),
		Devices: []config.DeviceConfig{
			{
				ID:                "flaky-dev",
				Name:              "Flaky Device",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(false),
				RouterOS:          config.RouterOSConfig{BaseURL: server.URL, Username: "admin", Password: "secret"},
			},
		},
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

	// First call fails (HTTP 502): returns empty, must NOT be cached.
	if terms := manager.AccessTerminals("flaky-dev"); len(terms) != 0 {
		t.Fatalf("expected empty terminals during outage, got %+v", terms)
	}
	if ifaceCalls.Load() != 1 {
		t.Fatalf("expected 1 interface call on failure, got %d", ifaceCalls.Load())
	}

	// Router recovers immediately; next call must retry immediately and succeed.
	healthy.Store(true)
	terms := manager.AccessTerminals("flaky-dev")
	if len(terms) != 1 || terms[0].DisplayName != "macbook" {
		t.Fatalf("expected immediate retry to succeed after recovery, got %+v", terms)
	}
	if ifaceCalls.Load() != 2 {
		t.Fatalf("expected 2 interface calls after recovery retry, got %d", ifaceCalls.Load())
	}

	// Subsequent call within TTL uses cache (no 3rd fetch).
	scope := manager.AccessScope("flaky-dev")
	if len(scope.Prefixes) == 0 {
		t.Fatalf("expected cached scope after recovery, got %+v", scope)
	}
	if ifaceCalls.Load() != 2 {
		t.Fatalf("expected cached hit after successful recovery, got %d interface calls", ifaceCalls.Load())
	}
}

func TestOnDemandDeduplicatesConcurrentSameDeviceFetches(t *testing.T) {
	var ifaceCalls atomic.Int64
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(newOnDemandTestHandler(t, func(r *http.Request) bool {
		if r.URL.Path == "/rest/interface" {
			ifaceCalls.Add(1)
			once.Do(func() { close(started) })
			<-release
		}
		return true
	}))
	defer server.Close()

	cfg := config.Config{
		DataDir: t.TempDir(),
		Devices: []config.DeviceConfig{
			{
				ID:                "shared-dev",
				Name:              "Shared Device",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(false),
				RouterOS:          config.RouterOSConfig{BaseURL: server.URL, Username: "admin", Password: "secret"},
			},
		},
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

	const callers = 6
	results := make([][]accesscontrol.Terminal, callers)
	var wg sync.WaitGroup
	wg.Add(callers)

	// Start first caller and wait until its fetch is inflight, then fan out the rest.
	go func() {
		defer wg.Done()
		results[0] = manager.AccessTerminals("shared-dev")
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("initial on-demand fetch did not start")
	}

	for i := 1; i < callers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			results[idx] = manager.AccessTerminals("shared-dev")
		}()
	}
	// Let peer callers enter loadOnDemand and wait on inflight channel.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := ifaceCalls.Load(); got != 1 {
		t.Fatalf("expected concurrent callers to deduplicate into 1 fetch, got %d", got)
	}
	for i, terms := range results {
		if len(terms) != 1 || terms[0].DisplayName != "macbook" {
			t.Fatalf("caller %d got unexpected terminals: %+v", i, terms)
		}
	}
}

// The policy compiler must be able to tell "not read yet" from "no networks":
// compiling with an empty scope would remove the local network exceptions.
func TestAccessScopeIsUnknownUntilFirstRefresh(t *testing.T) {
	mon := &Monitor{}
	manager := &MonitorManager{items: map[string]*managedMonitor{"home": {device: config.DeviceConfig{ID: "home", Enabled: true}, monitor: mon}}}
	if !manager.AccessScope("home").Unknown {
		t.Fatal("scope before the first refresh must be unknown")
	}
	mon.snapshot.TerminalScope.Mode = "auto"
	if manager.AccessScope("home").Unknown {
		t.Fatal("scope after a refresh must be known even without networks")
	}
}
