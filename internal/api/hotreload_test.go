package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"rosboard/internal/config"
	"rosboard/internal/policyv2"
	"rosboard/internal/service"
	"rosboard/internal/store"
)

func TestSettingsAndDeviceMutationsHotReloadWithoutRestart(t *testing.T) {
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
				ID:                "dev-1",
				Name:              "边缘路由",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(false),
				SortOrder:         1,
				RouterOS: config.RouterOSConfig{
					BaseURL:  "http://127.0.0.1:1",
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
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go manager.Start(ctx)

	policyManager := policyv2.NewManager(nil)
	var restarts atomic.Int32
	server := NewServerWithPolicyManager(cfg, manager, storage, nil, func() { restarts.Add(1) }, policyManager)
	server.auth = nil
	server.SetRuntimeSync(&RuntimeSync{
		SyncDevice: func(nextCfg config.Config, device config.DeviceConfig) error {
			return manager.ReconcileDevice(nextCfg, device)
		},
		RemoveDevice: func(deviceID string) {
			manager.RemoveDevice(deviceID)
			policyManager.UnregisterApplier(deviceID)
		},
		SyncCollection: func(nextCfg config.Config) error {
			return manager.ReloadCollection(nextCfg)
		},
		SyncRecognition: func(nextCfg config.Config, deviceIDs []string) error {
			for _, id := range deviceIDs {
				if dev, ok := nextCfg.Device(id); ok {
					if err := manager.ReconcileDevice(nextCfg, dev); err != nil {
						return err
					}
				}
			}
			return nil
		},
	})

	assertNoRestart := func(t *testing.T, rec *httptest.ResponseRecorder, wantCode int) {
		t.Helper()
		if rec.Code != wantCode {
			t.Fatalf("status = %d, want %d: %s", rec.Code, wantCode, rec.Body.String())
		}
		var payload struct {
			Restarting bool `json:"restarting"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if payload.Restarting {
			t.Fatalf("expected restarting=false with RuntimeSync, got body: %s", rec.Body.String())
		}
		if restarts.Load() != 0 {
			t.Fatalf("expected 0 restarts, got %d", restarts.Load())
		}
	}

	// 1. Update collection settings -> hot-reloaded without restart
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/settings/collection", bytes.NewReader([]byte(`{"pollIntervalSeconds":15,"realtimePollIntervalSeconds":2,"terminalPollIntervalSeconds":6,"sampleRetentionHours":24}`)))
	server.ServeHTTP(rec, req)
	assertNoRestart(t, rec, http.StatusOK)

	// 2. Update recognition settings -> hot-reloaded without restart
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/settings/recognition", bytes.NewReader([]byte(`{"devices":[{"id":"dev-1","protocolAnalysis":true,"mosdns":{"enabled":false,"baseUrl":"","syncIntervalMinutes":5,"matchWindowMinutes":30}}]}`)))
	server.ServeHTTP(rec, req)
	assertNoRestart(t, rec, http.StatusOK)
	if !manager.RecognitionStatus("dev-1").ProtocolAnalysis {
		t.Fatal("expected RecognitionStatus.ProtocolAnalysis=true immediately after hot-reload")
	}

	// 3. Rename management-only device -> hot-reloaded without restart
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/devices/dev-1", bytes.NewReader([]byte(`{"name":"边缘路由2","enabled":true,"monitoringEnabled":false,"scheme":"http","host":"127.0.0.1","port":1,"username":"admin","password":"","trafficScope":{"mode":"auto"},"terminalScope":{"mode":"auto"}}`)))
	server.ServeHTTP(rec, req)
	assertNoRestart(t, rec, http.StatusOK)

	// 4. Direct delete rejects with 409 while write gate is held.
	releaseGate, ok := policyManager.WriteGate().TryAcquire("dev-1")
	if !ok {
		t.Fatal("failed to acquire write gate")
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/devices/dev-1/data", bytes.NewReader([]byte(`{"confirmation":"边缘路由2"}`)))
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		releaseGate()
		t.Fatalf("expected 409 when write gate busy, got %d: %s", rec.Code, rec.Body.String())
	}
	releaseGate()

	// 5. Direct delete device -> hot-removed without restart
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/devices/dev-1/data", bytes.NewReader([]byte(`{"confirmation":"边缘路由2"}`)))
	server.ServeHTTP(rec, req)
	assertNoRestart(t, rec, http.StatusOK)
	if _, err := manager.Monitor("dev-1"); err != service.ErrDeviceNotFound {
		t.Fatalf("expected ErrDeviceNotFound after hot delete, got %v", err)
	}
}

func TestClearAccountPreservesMonitoringFlagAndQuickReplaceReenablesDevice(t *testing.T) {
	ros := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/system/identity":
			_, _ = w.Write([]byte(`{"name":"MainROS"}`))
		case "/rest/system/resource":
			_, _ = w.Write([]byte(`{"version":"7.18","board-name":"RB5009","platform":"MikroTik"}`))
		case "/rest/interface":
			_, _ = w.Write([]byte(`[{"name":"ether1","type":"ether","running":"true","disabled":"false"},{"name":"bridge","type":"bridge","running":"true","disabled":"false"}]`))
		case "/rest/ip/address":
			_, _ = w.Write([]byte(`[{"address":"192.168.88.1/24","network":"192.168.88.0","interface":"bridge","actual-interface":"bridge","disabled":"false"}]`))
		case "/rest/ip/route":
			_, _ = w.Write([]byte(`[{"dst-address":"0.0.0.0/0","gateway":"ether1","active":"true","disabled":"false"}]`))
		case "/rest/routing/route":
			_, _ = w.Write([]byte(`[{"afi":"ip4","dst-address":"0.0.0.0/0","gateway":"ether1","immediate-gw":"ether1","active":"true","disabled":"false"}]`))
		case "/rest/interface/list":
			_, _ = w.Write([]byte(`[{"name":"WAN"},{"name":"LAN"}]`))
		case "/rest/interface/list/member":
			_, _ = w.Write([]byte(`[{"list":"WAN","interface":"ether1","disabled":"false"},{"list":"LAN","interface":"bridge","disabled":"false"}]`))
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
				ID:                "dev-acct",
				Name:              "主路由",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(true),
				SortOrder:         1,
				RouterOS: config.RouterOSConfig{
					BaseURL:  ros.URL,
					Username: "olduser",
					Password: "oldpassword",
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
	server := NewServerWithPolicyManager(cfg, manager, storage, nil, nil, policyv2.NewManager(nil))
	server.auth = nil
	server.SetRuntimeSync(&RuntimeSync{
		SyncDevice: func(nextCfg config.Config, device config.DeviceConfig) error {
			return manager.ReconcileDevice(nextCfg, device)
		},
	})

	// 1. Clear account disables device but preserves persisted MonitoringEnabled=true preference.
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/devices/dev-acct/account", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE account = %d: %s", rec.Code, rec.Body.String())
	}
	cleared, ok := server.configSnapshot().Device("dev-acct")
	if !ok || cleared.Enabled {
		t.Fatalf("expected device disabled after clearing account: %+v", cleared)
	}
	if cleared.MonitoringEnabled == nil || !*cleared.MonitoringEnabled {
		t.Fatalf("expected persisted MonitoringEnabled=true to be preserved, got %v", cleared.MonitoringEnabled)
	}

	// 2. Quick account replacement re-enables device AND restores monitoring.
	createRec := httptest.NewRecorder()
	server.ServeHTTP(createRec, httptest.NewRequest(http.MethodPost, "/api/device-onboarding/sessions", bytes.NewReader([]byte(`{"deviceId":"dev-acct"}`))))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create provisioning session = %d: %s", createRec.Code, createRec.Body.String())
	}
	var sessionResp struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &sessionResp); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	completeRec := httptest.NewRecorder()
	server.ServeHTTP(completeRec, httptest.NewRequest(http.MethodPost, "/api/device-onboarding/sessions/"+sessionResp.SessionID+"/complete", bytes.NewReader([]byte(`{"trafficScope":{"mode":"auto"},"terminalScope":{"mode":"auto"}}`))))
	if completeRec.Code != http.StatusCreated {
		t.Fatalf("complete replacement = %d: %s", completeRec.Code, completeRec.Body.String())
	}
	restored, ok := server.configSnapshot().Device("dev-acct")
	if !ok || !restored.Enabled || !restored.MonitoringFlag() {
		t.Fatalf("expected device re-enabled with monitoring preserved after quick account replace, got enabled=%v monitoring=%v", restored.Enabled, restored.MonitoringFlag())
	}
}
