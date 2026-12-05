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

	// 4. Direct delete device -> hot-removed without restart
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/devices/dev-1/data", bytes.NewReader([]byte(`{"confirmation":"边缘路由2"}`)))
	server.ServeHTTP(rec, req)
	assertNoRestart(t, rec, http.StatusOK)
	if _, err := manager.Monitor("dev-1"); err != service.ErrDeviceNotFound {
		t.Fatalf("expected ErrDeviceNotFound after hot delete, got %v", err)
	}
}
