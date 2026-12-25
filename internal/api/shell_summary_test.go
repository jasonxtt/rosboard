package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"rosboard/internal/config"
	"rosboard/internal/model"
	"rosboard/internal/service"
	"rosboard/internal/store"
)

func TestShellSummaryEndpoint(t *testing.T) {
	assets := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><html></html>")},
	}

	// 1. Empty snapshot returns non-nil empty arrays [] rather than null, and omits heavy dashboard keys.
	emptyMon := service.NewMonitor(config.Config{}, nil, nil, nil)
	server := NewServer(config.Config{}, emptyMon, assets)

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/shell-summary", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/shell-summary = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(raw) != 2 || string(raw["alerts"]) != "[]" || string(raw["warnings"]) != "[]" {
		t.Fatalf("unexpected empty shell summary payload: %s", rec.Body.String())
	}

	// 2. Populated snapshot returns alerts and warnings without heavy payload fields.
	now := time.Now().UTC().Truncate(time.Second)
	populatedMon := service.NewMonitor(config.Config{}, nil, nil, nil)
	populatedMon.SeedSnapshot(model.DashboardSnapshot{
		Overview: model.Overview{RouterName: "RB5009", UpdatedAt: now},
		Alerts: []model.AlertEvent{
			{ID: "a1", Level: "warning", Source: "cpu", Message: "high cpu", Timestamp: now},
		},
		Warnings: []string{"wan flapping"},
		Terminals: []model.Terminal{
			{ID: "t1", DisplayName: "macbook"},
		},
	})
	popServer := NewServer(config.Config{}, populatedMon, assets)

	rec = httptest.NewRecorder()
	popServer.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/shell-summary", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/shell-summary (populated) = %d, want 200", rec.Code)
	}
	var summary struct {
		Alerts   []model.AlertEvent `json:"alerts"`
		Warnings []string           `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode populated summary: %v", err)
	}
	if len(summary.Alerts) != 1 || summary.Alerts[0].ID != "a1" || len(summary.Warnings) != 1 || summary.Warnings[0] != "wan flapping" {
		t.Fatalf("unexpected populated summary: %+v", summary)
	}
	var rawPop map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rawPop); err != nil {
		t.Fatalf("decode raw populated summary: %v", err)
	}
	if _, hasTerminals := rawPop["terminals"]; hasTerminals {
		t.Fatalf("/api/shell-summary must not include heavy dashboard fields: %s", rec.Body.String())
	}

	// 3. Non-GET method is rejected with 405 and Allow: GET.
	rec = httptest.NewRecorder()
	popServer.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/shell-summary", nil))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST /api/shell-summary = %d (Allow=%q), want 405 GET", rec.Code, rec.Header().Get("Allow"))
	}

	// 4. Management-only device returns 503 monitoring_disabled.
	dataDir := t.TempDir()
	cfg := config.Config{
		DataDir: dataDir,
		Devices: []config.DeviceConfig{
			{
				ID:                "managed-only",
				Name:              "Branch ROS",
				Enabled:           true,
				MonitoringEnabled: config.BoolPtr(false),
				RouterOS:          config.RouterOSConfig{BaseURL: "http://127.0.0.1:1", Username: "admin", Password: "secret"},
			},
		},
	}
	storage, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer storage.Close()
	manager, err := service.NewMonitorManager(cfg, storage, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	managedServer := NewServerWithAuth(cfg, manager, storage, assets, nil, nil)
	rec = httptest.NewRecorder()
	managedServer.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/shell-summary?device=managed-only", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /api/shell-summary?device=managed-only = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	var errPayload map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &errPayload)
	if errPayload["code"] != "monitoring_disabled" {
		t.Fatalf("expected code=monitoring_disabled, got %+v", errPayload)
	}
}

func TestServeAppSecurityHeadersAndAssetCaching(t *testing.T) {
	assets := fstest.MapFS{
		"index.html":            {Data: []byte("<!doctype html><html><body>rosboard</body></html>")},
		"assets/app-abc123.js":  {Data: []byte("console.log('ok');")},
		"assets/style-def456.css": {Data: []byte("body{}")},
	}
	server := NewServer(config.Config{}, nil, assets)

	cases := []struct {
		name         string
		path         string
		wantStatus   int
		wantCache    string
	}{
		{
			name:       "root index.html",
			path:       "/",
			wantStatus: http.StatusOK,
			wantCache:  "no-cache",
		},
		{
			name:       "SPA fallback route",
			path:       "/overview/terminals",
			wantStatus: http.StatusOK,
			wantCache:  "no-cache",
		},
		{
			name:       "hashed Vite JS asset",
			path:       "/assets/app-abc123.js",
			wantStatus: http.StatusOK,
			wantCache:  "public, max-age=31536000, immutable",
		},
		{
			name:       "hashed Vite CSS asset",
			path:       "/assets/style-def456.css",
			wantStatus: http.StatusOK,
			wantCache:  "public, max-age=31536000, immutable",
		},
		{
			name:       "asset of a previous build",
			path:       "/assets/app-old999.js",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.wantStatus {
				t.Fatalf("GET %s = %d, want %d", tc.path, rec.Code, tc.wantStatus)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Fatalf("GET %s Cache-Control = %q, want %q", tc.path, got, tc.wantCache)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("GET %s X-Content-Type-Options = %q, want nosniff", tc.path, got)
			}
			if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
				t.Fatalf("GET %s X-Frame-Options = %q, want DENY", tc.path, got)
			}
			if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
				t.Fatalf("GET %s Referrer-Policy = %q, want same-origin", tc.path, got)
			}
		})
	}
}
