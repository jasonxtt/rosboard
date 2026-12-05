package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"rosboard/internal/config"
	"rosboard/internal/routeros"
	"rosboard/internal/store"
)

func TestDiscoverTerminalsAndScopeOnDemand(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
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
	hitsAfterFirst := hits
	if hitsAfterFirst == 0 {
		t.Fatal("expected RouterOS REST queries on first on-demand discovery")
	}

	scope := manager.AccessScope("managed-only")
	if hits != hitsAfterFirst {
		t.Fatalf("expected second call within TTL to use cache, hits went %d -> %d", hitsAfterFirst, hits)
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
	emptyTerms, emptyScope := DiscoverTerminalsAndScope(context.Background(), config.RouterOSConfig{}, (*routeros.Client)(nil))
	if len(emptyTerms) != 0 || len(emptyScope.Prefixes) != 0 {
		t.Fatalf("expected empty result for nil client")
	}
}
