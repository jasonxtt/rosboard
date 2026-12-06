package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"rosboard/internal/config"
	"rosboard/internal/service"
	"rosboard/internal/store"
)

func TestManagementOnlyDeviceAPIContracts(t *testing.T) {
	ros := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/interface":
			_, _ = w.Write([]byte(`[{"name":"bridge","type":"bridge","running":"true","disabled":"false"}]`))
		case "/rest/ip/address":
			_, _ = w.Write([]byte(`[{"address":"192.168.50.1/24","network":"192.168.50.0","interface":"bridge","actual-interface":"bridge","disabled":"false"}]`))
		case "/rest/interface/list":
			_, _ = w.Write([]byte(`[{"name":"LAN"}]`))
		case "/rest/interface/list/member":
			_, _ = w.Write([]byte(`[{"list":"LAN","interface":"bridge","disabled":"false"}]`))
		case "/rest/ip/dhcp-server/lease":
			_, _ = w.Write([]byte(`[{"address":"192.168.50.11","mac-address":"AA:BB:CC:DD:EE:11","host-name":"nas","status":"bound"}]`))
		case "/rest/ip/arp":
			_, _ = w.Write([]byte(`[{"address":"192.168.50.11","mac-address":"AA:BB:CC:DD:EE:11","interface":"bridge","status":"reachable"}]`))
		case "/rest/container":
			_, _ = w.Write([]byte(`[]`))
		case "/rest/container/config":
			_, _ = w.Write([]byte(`{}`))
		case "/rest/container/mounts":
			_, _ = w.Write([]byte(`[]`))
		case "/rest/container/envs":
			_, _ = w.Write([]byte(`[]`))
		case "/rest/system/resource":
			_, _ = w.Write([]byte(`{"version":"7.18","architecture-name":"x86_64","board-name":"CHR"}`))
		case "/rest/disk":
			_, _ = w.Write([]byte(`[]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer ros.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := config.Config{
		Path:                        cfgPath,
		DataDir:                     dir,
		PollIntervalSeconds:         10,
		RealtimePollIntervalSeconds: 1,
		TerminalPollIntervalSeconds: 5,
		SampleRetentionHours:        48,
		Devices: []config.DeviceConfig{
			{
				ID:                "managed-only",
				Name:              "容器节点",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(false),
				SortOrder:         1,
				RouterOS: config.RouterOSConfig{
					BaseURL:  ros.URL,
					Username: "admin",
					Password: "secret",
				},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	storage, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer storage.Close()
	manager, err := service.NewMonitorManager(cfg, storage, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	server := NewServerWithPolicyManager(cfg, manager, storage, nil, nil, nil)
	server.auth = nil

	// 1. /api/devices exposes enabled=true, monitoringEnabled=false
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/devices", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/devices = %d: %s", rec.Code, rec.Body.String())
	}
	var devResp struct {
		Devices []struct {
			ID                string `json:"id"`
			Enabled           bool   `json:"enabled"`
			MonitoringEnabled bool   `json:"monitoringEnabled"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &devResp); err != nil {
		t.Fatalf("decode /api/devices: %v", err)
	}
	if len(devResp.Devices) != 1 || !devResp.Devices[0].Enabled || devResp.Devices[0].MonitoringEnabled {
		t.Fatalf("unexpected /api/devices payload: %+v", devResp.Devices)
	}

	// 2. /api/fleet-overview places the device in managedOnlyDevices
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/fleet-overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/fleet-overview = %d", rec.Code)
	}
	var fleetResp struct {
		TotalDevices       int `json:"totalDevices"`
		ManagedOnlyDevices []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"managedOnlyDevices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &fleetResp); err != nil {
		t.Fatalf("decode /api/fleet-overview: %v", err)
	}
	if fleetResp.TotalDevices != 0 || len(fleetResp.ManagedOnlyDevices) != 1 || fleetResp.ManagedOnlyDevices[0].ID != "managed-only" {
		t.Fatalf("unexpected fleet overview: %+v", fleetResp)
	}

	// 3. /api/dashboard returns 503 with code=monitoring_disabled
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard?device=managed-only", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /api/dashboard = %d, want 503", rec.Code)
	}
	var dashErr struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dashErr)
	if dashErr.Code != "monitoring_disabled" {
		t.Fatalf("dashboard error code = %q, want monitoring_disabled", dashErr.Code)
	}

	// 4. /api/containers works normally (not 404)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/containers?device=managed-only", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/containers = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// 5. /api/access-control returns monitoringEnabled=false and on-demand terminals
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/access-control/devices/managed-only", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/access-control = %d: %s", rec.Code, rec.Body.String())
	}
	var accessResp struct {
		Device struct {
			Enabled           bool `json:"enabled"`
			MonitoringEnabled bool `json:"monitoringEnabled"`
		} `json:"device"`
		Terminals []struct {
			DisplayName string `json:"displayName"`
		} `json:"terminals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &accessResp); err != nil {
		t.Fatalf("decode access-control: %v", err)
	}
	if !accessResp.Device.Enabled || accessResp.Device.MonitoringEnabled {
		t.Fatalf("unexpected access device flags: %+v", accessResp.Device)
	}
	if len(accessResp.Terminals) != 1 || accessResp.Terminals[0].DisplayName != "nas" {
		t.Fatalf("expected 1 on-demand terminal 'nas', got %+v", accessResp.Terminals)
	}

	// 6. Turning monitoring off via PUT /api/devices/{id} succeeds even when router is unreachable
	ros.Close()
	scheme, host, port := routerOSConnectionParts(ros.URL)
	body, _ := json.Marshal(map[string]any{
		"name":              "容器节点",
		"enabled":           true,
		"monitoringEnabled": false,
		"scheme":            scheme,
		"host":              host,
		"port":              port,
		"username":          "admin",
		"password":          "",
		"trafficScope":      map[string]any{"mode": "auto"},
		"terminalScope":     map[string]any{"mode": "auto"},
		"deferRestart":      true,
	})
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/devices/managed-only", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/devices/managed-only (offline toggle off) = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDirectDeleteActiveDevicePurgesAndReturnsCleanupScript(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := config.Config{
		Path:                        cfgPath,
		DataDir:                     dir,
		PollIntervalSeconds:         10,
		RealtimePollIntervalSeconds: 1,
		TerminalPollIntervalSeconds: 5,
		SampleRetentionHours:        48,
		Devices: []config.DeviceConfig{
			{
				ID:        "active-managed",
				Name:      "副路由",
				Enabled:   true,
				SortOrder: 1,
				ManagedAccount: &config.ManagedRouterOSAccount{
					Username:  "rosboard_0123456789abcdef",
					GroupName: "rosboard_g_0123456789abcdef",
				},
				RouterOS: config.RouterOSConfig{
					BaseURL:  "http://10.0.0.2",
					Username: "rosboard_0123456789abcdef",
					Password: "secret",
				},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	storage, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer storage.Close()

	server := NewServerWithPolicyManager(cfg, nil, storage, nil, nil, nil)
	server.auth = nil

	// Wrong confirmation is rejected.
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodDelete, "/api/devices/active-managed/data", bytes.NewReader([]byte(`{"confirmation":"wrong"}`)))
	badReq.Header.Set("Content-Type", "application/json")
	server.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("wrong confirmation = %d, want 400", badRec.Code)
	}

	// Exact confirmation deletes the active device directly and returns cleanup script.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/devices/active-managed/data", bytes.NewReader([]byte(`{"confirmation":"副路由"}`)))
	req.Header.Set("Content-Type", "application/json")
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE active device = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool `json:"ok"`
		Cleanup *struct {
			Username string `json:"username"`
			Script   string `json:"script"`
		} `json:"cleanup"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.OK || resp.Cleanup == nil || resp.Cleanup.Username != "rosboard_0123456789abcdef" || resp.Cleanup.Script == "" {
		t.Fatalf("expected cleanup script in direct delete response, got %+v", resp)
	}
	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(loaded.Devices) != 0 {
		t.Fatalf("expected device removed from config, got %+v", loaded.Devices)
	}
}
