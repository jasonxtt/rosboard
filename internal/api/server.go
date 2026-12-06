package api

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/applicationpreset"
	"rosboard/internal/auth"
	"rosboard/internal/buildinfo"
	"rosboard/internal/config"
	"rosboard/internal/containers"
	"rosboard/internal/diagnostics"
	"rosboard/internal/model"
	"rosboard/internal/policy"
	"rosboard/internal/policyv2"
	"rosboard/internal/routeros"
	"rosboard/internal/service"
	"rosboard/internal/store"
	"rosboard/internal/update"
)

type Server struct {
	containers        *containers.Service
	restartPending    atomic.Bool
	updater           *update.Manager
	mutationMu        sync.RWMutex
	cfgMu             sync.RWMutex
	deviceSaveMu      sync.Mutex
	diagnosticsMu     sync.Mutex
	cfg               config.Config
	monitor           *service.Monitor
	manager           *service.MonitorManager
	policy            *policyv2.Manager
	store             *store.Store
	assets            fs.FS
	allowedCIDRs      []*net.IPNet
	trustedProxyCIDRs []*net.IPNet
	trustAllProxies   bool
	fileServer        http.Handler
	restart           func()
	auth              *auth.Service
	tickets           *verificationTickets
	provisioning      *provisioningSessions
	sourceFetcher     *policy.SourceFetcher
	// accessTerminalsFn lets tests inject a terminal snapshot; nil means the
	// live monitor snapshot is used.
	accessTerminalsFn func(deviceID string) []accesscontrol.Terminal
	previewMu         sync.Mutex
	previews          map[string]policyPreviewEntry
	presetPreviews    map[string]applicationPresetPreview
	presetRegistry    *applicationpreset.Registry
	deepDiagnostics   map[string]bool
	deepReports       map[string]diagnostics.DeepReport
	diagnosticLogs    diagnostics.LogSource
	runtimeSync       *RuntimeSync
	containerCtxMu    sync.RWMutex
	containerCtx      context.Context
}

// RuntimeSync applies configuration mutations to live in-process runtimes
// (monitors, MosDNS synchronizers, policy appliers, container workers) so
// routine settings changes take effect immediately without restarting.
type RuntimeSync struct {
	SyncDevice      func(cfg config.Config, device config.DeviceConfig) error
	RemoveDevice    func(deviceID string)
	SyncCollection  func(cfg config.Config) error
	SyncRecognition func(cfg config.Config, deviceIDs []string) error
}

func (s *Server) SetRuntimeSync(sync *RuntimeSync) {
	s.runtimeSync = sync
}

func (s *Server) applyDeviceRuntime(deviceID string) bool {
	if s.runtimeSync != nil && s.runtimeSync.SyncDevice != nil {
		cfg := s.configSnapshot()
		if device, ok := cfg.Device(deviceID); ok {
			if err := s.runtimeSync.SyncDevice(cfg, device); err == nil {
				return false
			} else {
				log.Printf("runtime hot-reload failed for device %s: %v", deviceID, err)
			}
		} else if s.runtimeSync.RemoveDevice != nil {
			s.runtimeSync.RemoveDevice(deviceID)
			return false
		}
	}
	if s.restart != nil {
		s.scheduleRestart()
		return true
	}
	return false
}

func (s *Server) applyRemoveDeviceRuntime(deviceID string) bool {
	if s.runtimeSync != nil && s.runtimeSync.RemoveDevice != nil {
		s.runtimeSync.RemoveDevice(deviceID)
		return false
	}
	if s.restart != nil {
		s.scheduleRestart()
		return true
	}
	return false
}

func (s *Server) applyCollectionRuntime() bool {
	if s.runtimeSync != nil && s.runtimeSync.SyncCollection != nil {
		if err := s.runtimeSync.SyncCollection(s.configSnapshot()); err == nil {
			return false
		} else {
			log.Printf("runtime hot-reload failed for collection settings: %v", err)
		}
	}
	if s.restart != nil {
		s.scheduleRestart()
		return true
	}
	return false
}

func (s *Server) applyRecognitionRuntime(deviceIDs []string) bool {
	if s.runtimeSync != nil && s.runtimeSync.SyncRecognition != nil {
		if err := s.runtimeSync.SyncRecognition(s.configSnapshot(), deviceIDs); err == nil {
			return false
		} else {
			log.Printf("runtime hot-reload failed for recognition settings (%v): %v", deviceIDs, err)
		}
	}
	if s.restart != nil {
		s.scheduleRestart()
		return true
	}
	return false
}

func NewServer(cfg config.Config, monitor *service.Monitor, assets fs.FS) *Server {
	return NewServerWithRestart(cfg, monitor, assets, nil)
}

func NewServerWithProvisioning(cfg config.Config, monitor *service.Monitor, assets fs.FS, restart func()) *Server {
	return &Server{
		cfg:               cfg,
		containers:        containers.NewServiceWithState(cfg.DataDir),
		monitor:           monitor,
		assets:            assets,
		allowedCIDRs:      parseCIDRs(cfg.AllowedCIDRs),
		trustedProxyCIDRs: parseCIDRs(cfg.TrustedProxyCIDRs.CIDRs),
		trustAllProxies:   cfg.TrustedProxyCIDRs.TrustAll,
		fileServer:        http.FileServer(http.FS(assets)),
		restart:           restart,
		tickets:           newVerificationTickets(),
		provisioning:      newProvisioningSessions(),
		sourceFetcher:     policy.NewSourceFetcher(policy.FetcherOptions{}),
	}
}

func NewServerWithRestart(cfg config.Config, monitor *service.Monitor, assets fs.FS, restart func()) *Server {
	return &Server{
		cfg:               cfg,
		containers:        containers.NewServiceWithState(cfg.DataDir),
		monitor:           monitor,
		assets:            assets,
		allowedCIDRs:      parseCIDRs(cfg.AllowedCIDRs),
		trustedProxyCIDRs: parseCIDRs(cfg.TrustedProxyCIDRs.CIDRs),
		trustAllProxies:   cfg.TrustedProxyCIDRs.TrustAll,
		fileServer:        http.FileServer(http.FS(assets)),
		restart:           restart,
		tickets:           newVerificationTickets(),
		provisioning:      newProvisioningSessions(),
		sourceFetcher:     policy.NewSourceFetcher(policy.FetcherOptions{}),
	}
}

func NewServerWithManager(cfg config.Config, manager *service.MonitorManager, storage *store.Store, assets fs.FS, restart func()) *Server {
	var authService *auth.Service
	if storage != nil {
		authService = auth.New(storage)
	}
	return &Server{
		cfg:               cfg,
		containers:        containers.NewServiceWithState(cfg.DataDir),
		manager:           manager,
		store:             storage,
		assets:            assets,
		allowedCIDRs:      parseCIDRs(cfg.AllowedCIDRs),
		trustedProxyCIDRs: parseCIDRs(cfg.TrustedProxyCIDRs.CIDRs),
		trustAllProxies:   cfg.TrustedProxyCIDRs.TrustAll,
		fileServer:        http.FileServer(http.FS(assets)),
		restart:           restart,
		auth:              authService,
		tickets:           newVerificationTickets(),
		provisioning:      newProvisioningSessions(),
		sourceFetcher:     policy.NewSourceFetcher(policy.FetcherOptions{}),
	}
}

func NewServerWithPolicyManager(cfg config.Config, manager *service.MonitorManager, storage *store.Store, assets fs.FS, restart func(), policyManager *policyv2.Manager) *Server {
	server := NewServerWithManager(cfg, manager, storage, assets, restart)
	server.policy = policyManager
	server.containers.DownloadSnapshot = server.downloadSnapshot
	server.containers.DeviceFor = func(id string) (config.DeviceConfig, bool) { return server.configSnapshot().Device(id) }
	if policyManager != nil {
		server.containers.NativeGate = policyManager.WriteGate()
	}
	for _, device := range cfg.Devices {
		if device.Enabled && !device.Archived {
			if err := server.containers.RestoreNative(device); err != nil {
				log.Print("container journal restoration failed; device writes are blocked")
			}
		}
	}
	return server
}

func NewServerWithAuth(cfg config.Config, manager *service.MonitorManager, storage *store.Store, assets fs.FS, restart func(), authService *auth.Service) *Server {
	server := NewServerWithManager(cfg, manager, storage, assets, restart)
	server.auth = authService
	return server
}

func (s *Server) SetApplicationPresetRegistry(registry *applicationpreset.Registry) {
	s.presetRegistry = registry
}

func (s *Server) SetDiagnosticLogSource(source diagnostics.LogSource) {
	s.diagnosticLogs = source
}

func (s *Server) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if strings.HasPrefix(request.URL.Path, "/api/") {
		setSecurityHeaders(writer)
		if !s.allowed(request) {
			if isPolicyRoutingPath(request.URL.Path) || isTargetListPath(request.URL.Path) {
				writePolicyError(writer, http.StatusForbidden, "cidr_forbidden", "request is outside the allowed network", nil)
			} else {
				writeError(writer, http.StatusForbidden, "forbidden")
			}
			return
		}
		if s.auth != nil && !s.sameOriginWrite(request) {
			if isPolicyRoutingPath(request.URL.Path) || isTargetListPath(request.URL.Path) {
				writePolicyError(writer, http.StatusForbidden, "cross_origin_denied", "cross-origin request denied", nil)
			} else {
				writeError(writer, http.StatusForbidden, "cross-origin request denied")
			}
			return
		}
		if s.auth != nil && !publicAPI(request.URL.Path, request.Method) {
			session, ok := s.authenticateRequest(writer, request)
			if !ok {
				return
			}
			request = request.WithContext(withRequestSession(request.Context(), session))
			phaseAllowed, phaseErr := s.phaseAllows(request)
			if phaseErr != nil {
				writeAPIError(writer, http.StatusInternalServerError, "setup_state_failed", "failed to load setup state")
				return
			}
			if !phaseAllowed {
				writeAPIError(writer, http.StatusConflict, "onboarding_required", "complete setup before using this API")
				return
			}
		}
		if s.updater != nil && request.Method != http.MethodGet && request.Method != http.MethodHead {
			if request.URL.Path == "/api/settings/update/install" {
				s.mutationMu.Lock()
				defer s.mutationMu.Unlock()
			} else {
				s.mutationMu.RLock()
				defer s.mutationMu.RUnlock()
				if s.updater.Active() {
					writeAPIError(writer, http.StatusConflict, "update_in_progress", "更新正在进行，请稍后再操作")
					return
				}
			}
		}
		s.serveAPI(writer, request)
		return
	}

	s.serveApp(writer, request)
}

func (s *Server) serveAPI(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/api/containers" || strings.HasPrefix(request.URL.Path, "/api/containers/") {
		s.serveContainers(writer, request)
		return
	}
	if request.URL.Path == "/api/settings/download-proxy" || request.URL.Path == "/api/settings/download-proxy/test" {
		s.serveDownloadProxy(writer, request)
		return
	}
	if updatePath(request.URL.Path) {
		s.serveUpdate(writer, request)
		return
	}
	if isDiagnosticsPath(request.URL.Path) {
		s.serveDiagnostics(writer, request)
		return
	}
	if s.serveAuthAPI(writer, request) {
		return
	}
	if isAccessControlPath(request.URL.Path) {
		s.serveAccessControlAPI(writer, request)
		return
	}
	if isTargetListPath(request.URL.Path) {
		s.serveTargetListAPI(writer, request)
		return
	}
	if isApplicationPresetPath(request.URL.Path) {
		s.serveApplicationPresetAPI(writer, request)
		return
	}
	if isPolicyRoutingPath(request.URL.Path) {
		s.servePolicyRoutingAPI(writer, request)
		return
	}
	if request.URL.Path == "/api/settings/connection" {
		s.serveConnectionSettings(writer, request)
		return
	}
	if request.URL.Path == "/api/settings/collection" {
		s.serveCollectionSettings(writer, request)
		return
	}
	if request.URL.Path == "/api/settings/recognition" {
		s.serveRecognitionSettings(writer, request)
		return
	}
	if request.URL.Path == "/api/settings/restart" {
		s.serveRestart(writer, request)
		return
	}
	if request.URL.Path == "/api/settings/full-reset" {
		s.serveFullReset(writer, request)
		return
	}
	if request.URL.Path == "/api/devices" && request.Method == http.MethodGet {
		writeJSON(writer, http.StatusOK, map[string]any{"devices": s.deviceStatuses(false), "archivedDevices": s.deviceStatuses(true)})
		return
	}
	if request.URL.Path == "/api/device-onboarding/sessions" {
		s.serveCreateProvisioningSession(writer, request)
		return
	}
	if strings.HasPrefix(request.URL.Path, "/api/device-onboarding/sessions/") {
		if strings.HasSuffix(request.URL.Path, "/preview") {
			s.serveProvisioningPreview(writer, request)
		} else {
			s.serveCompleteProvisioning(writer, request)
		}
		return
	}
	if request.URL.Path == "/api/devices/test-connection" {
		s.serveDeviceConnectionTest(writer, request)
		return
	}
	if request.URL.Path == "/api/devices/preview-scope" {
		s.serveDeviceScopePreview(writer, request)
		return
	}
	if request.URL.Path == "/api/devices" || strings.HasPrefix(request.URL.Path, "/api/devices/") {
		s.serveDeviceAPI(writer, request)
		return
	}
	if request.URL.Path == "/api/health" {
		writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "version": buildinfo.Current().Version, "pid": os.Getpid()})
		return
	}
	if request.URL.Path == "/api/fleet-overview" {
		if request.Method != http.MethodGet {
			writer.Header().Set("Allow", http.MethodGet)
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if s.manager == nil {
			writeJSON(writer, http.StatusOK, service.FleetOverview{Devices: []service.FleetDevice{}})
			return
		}
		writeJSON(writer, http.StatusOK, s.manager.FleetOverview(time.Now(), s.configSnapshot().Devices))
		return
	}
	if request.URL.Path == "/api/mosdns" {
		if request.Method != http.MethodGet {
			writer.Header().Set("Allow", http.MethodGet)
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		deviceID := strings.TrimSpace(request.URL.Query().Get("deviceId"))
		if deviceID == "" {
			writeError(writer, http.StatusBadRequest, "deviceId is required")
			return
		}
		writeJSON(writer, http.StatusOK, s.manager.MosDNSStatus(deviceID))
		return
	}
	if request.URL.Path == "/api/mosdns/observations" {
		if request.Method != http.MethodGet {
			writer.Header().Set("Allow", http.MethodGet)
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		deviceID := strings.TrimSpace(request.URL.Query().Get("deviceId"))
		if deviceID == "" {
			writeError(writer, http.StatusBadRequest, "deviceId is required")
			return
		}
		if s.store == nil {
			writeJSON(writer, http.StatusOK, map[string]any{"observations": []any{}})
			return
		}
		limit := 100
		if raw := strings.TrimSpace(request.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed <= 0 || parsed > 500 {
				writeError(writer, http.StatusBadRequest, "limit must be between 1 and 500")
				return
			}
			limit = parsed
		}
		deviceStore := s.store.ForDevice(deviceID)
		if deviceStore == nil {
			writeError(writer, http.StatusServiceUnavailable, "device store is unavailable")
			return
		}
		observations, err := deviceStore.DNSObservations(request.Context(), limit)
		if err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to load MosDNS observations")
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"observations": observations})
		return
	}
	if request.URL.Path == "/api/recognition" {
		if request.Method != http.MethodGet {
			writer.Header().Set("Allow", http.MethodGet)
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		deviceID := strings.TrimSpace(request.URL.Query().Get("deviceId"))
		if deviceID == "" {
			writeError(writer, http.StatusBadRequest, "deviceId is required")
			return
		}
		status := s.configRecognitionStatus(deviceID)
		if s.manager != nil {
			status = s.manager.RecognitionStatus(deviceID)
		}
		writeJSON(writer, http.StatusOK, status)
		return
	}
	if request.URL.Path == "/api/protocols" && !s.deviceProtocolAnalysisEnabled(request) {
		writeJSON(writer, http.StatusOK, map[string]any{"protocols": []any{}, "history": []any{}, "enabled": false})
		return
	}
	monitor, monitorErr := s.monitorFor(request)
	if monitorErr != nil && request.URL.Path != "/api/settings" {
		if errors.Is(monitorErr, service.ErrDeviceNotFound) {
			writeError(writer, http.StatusNotFound, monitorErr.Error())
			return
		}
		if errors.Is(monitorErr, service.ErrDeviceUnavailable) {
			requestedID := strings.TrimSpace(request.URL.Query().Get("device"))
			if requestedID != "" {
				if dev, ok := s.configSnapshot().Device(requestedID); ok && dev.ManagedEnabled() && !dev.MonitoringFlag() {
					writeAPIError(writer, http.StatusServiceUnavailable, "monitoring_disabled", "该设备处于仅管理模式，未开启状态采集")
					return
				}
			}
			writeError(writer, http.StatusServiceUnavailable, monitorErr.Error())
			return
		}
		writeJSON(writer, http.StatusServiceUnavailable, map[string]any{"setupRequired": true, "error": "routeros is not configured"})
		return
	}
	switch request.URL.Path {
	case "/api/overview":
		writeJSON(writer, http.StatusOK, monitor.Snapshot().Overview)
	case "/api/realtime":
		writeJSON(writer, http.StatusOK, monitor.Snapshot().Overview)
	case "/api/viewer-heartbeat":
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		activeUntil := monitor.ViewerHeartbeat()
		if s.manager != nil {
			activeUntil = s.manager.ViewerHeartbeat()
		}
		writeJSON(writer, http.StatusOK, map[string]any{"activeUntil": activeUntil})
	case "/api/terminal-viewer-heartbeat":
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"activeUntil": monitor.TerminalViewerHeartbeat()})
	case "/api/interfaces":
		writeJSON(writer, http.StatusOK, map[string]any{"interfaces": monitor.Snapshot().Interfaces})
	case "/api/terminals":
		writeJSON(writer, http.StatusOK, map[string]any{"terminals": monitor.Snapshot().Terminals})
	case "/api/capabilities":
		writeJSON(writer, http.StatusOK, map[string]any{"capabilities": monitor.Snapshot().Capabilities})
	case "/api/dashboard":
		writeJSON(writer, http.StatusOK, monitor.Snapshot())
	case "/api/shell-summary":
		if request.Method != http.MethodGet {
			methodNotAllowed(writer, http.MethodGet)
			return
		}
		snapshot := monitor.Snapshot()
		alerts := snapshot.Alerts
		if alerts == nil {
			alerts = []model.AlertEvent{}
		}
		warnings := snapshot.Warnings
		if warnings == nil {
			warnings = []string{}
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"alerts":   alerts,
			"warnings": warnings,
		})
	case "/api/settings":
		writeJSON(writer, http.StatusOK, s.settingsResponse())
	case "/api/load":
		windowName := request.URL.Query().Get("window")
		window := parseWindow(windowName)
		samples, err := monitor.LoadHistory(request.Context(), time.Now().UTC().Add(-window), loadWindowBucket(windowName))
		if err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to load history")
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"samples": samples})
	case "/api/traffic-history":
		windowName, window, bucket, ok := parseTrafficWindow(request.URL.Query().Get("window"))
		if !ok {
			writeError(writer, http.StatusBadRequest, "window must be one of 5m, 1h, 6h, or 24h")
			return
		}
		samples, err := monitor.TrafficHistory(request.Context(), time.Now().UTC().Add(-window), bucket)
		if err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to load traffic history")
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"window": windowName, "samples": samples, "trafficInterfaces": monitor.Snapshot().Overview.TrafficInterfaces})
	case "/api/protocols":
		history, err := monitor.ProtocolHistory(request.Context(), time.Now().UTC().Add(-30*time.Minute))
		if err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to load protocol history")
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"protocols": monitor.Snapshot().Protocols, "history": history, "enabled": true})
	case "/api/policies":
		writeJSON(writer, http.StatusOK, map[string]any{"policies": monitor.Snapshot().Policies})
	case "/api/routes":
		writeJSON(writer, http.StatusOK, map[string]any{"routes": monitor.Snapshot().Routes})
	case "/api/dhcp":
		writeJSON(writer, http.StatusOK, monitor.Snapshot().DHCP)
	default:
		if strings.HasPrefix(request.URL.Path, "/api/interfaces/") && request.Method == http.MethodGet {
			name, err := url.PathUnescape(strings.TrimPrefix(request.URL.Path, "/api/interfaces/"))
			if err != nil || name == "" {
				writeError(writer, http.StatusBadRequest, "invalid interface name")
				return
			}
			detail, ok, err := monitor.InterfaceDetail(request.Context(), name, time.Now().UTC().Add(-time.Hour))
			if err != nil {
				writeError(writer, http.StatusInternalServerError, "failed to load interface detail")
				return
			}
			if !ok {
				writeError(writer, http.StatusNotFound, "interface not found")
				return
			}
			writeJSON(writer, http.StatusOK, detail)
			return
		}
		if strings.HasPrefix(request.URL.Path, "/api/terminals/") {
			s.serveTerminalAPI(writer, request, monitor)
			return
		}
		writeError(writer, http.StatusNotFound, "not found")
	}
}

type settingsResponse struct {
	Connection  settingsConnection  `json:"connection"`
	Collection  settingsCollection  `json:"collection"`
	Diagnostics settingsDiagnostics `json:"diagnostics"`
	Devices     []settingsDevice    `json:"devices"`
}

type settingsDevice struct {
	ID                string                       `json:"id"`
	Name              string                       `json:"name"`
	Enabled           bool                         `json:"enabled"`
	MonitoringEnabled bool                         `json:"monitoringEnabled"`
	Archived          bool                         `json:"archived"`
	Scheme            string                       `json:"scheme"`
	Host              string                       `json:"host"`
	Port              int                          `json:"port"`
	Username          string                       `json:"username"`
	PasswordSet       bool                         `json:"passwordSet"`
	CleanupAvailable  bool                         `json:"cleanupAvailable"`
	TrafficInterfaces []string                     `json:"trafficInterfaces"`
	TrafficScope      config.TrafficScopeConfig    `json:"trafficScope"`
	TerminalCIDRs     []string                     `json:"terminalCidrs"`
	TerminalScope     config.TerminalScopeConfig   `json:"terminalScope"`
	ProtocolAnalysis  bool                         `json:"protocolAnalysis"`
	FeatureLibrary    settingsDeviceFeatureLibrary `json:"featureLibrary"`
	MosDNS            settingsDeviceMosDNS         `json:"mosdns"`
}

type settingsDeviceMosDNS struct {
	Enabled             bool   `json:"enabled"`
	BaseURL             string `json:"baseUrl"`
	SyncIntervalMinutes int    `json:"syncIntervalMinutes"`
	MatchWindowMinutes  int    `json:"matchWindowMinutes"`
}

type settingsDeviceFeatureLibrary struct {
	Enabled              bool   `json:"enabled"`
	SourceURL            string `json:"sourceUrl"`
	RefreshIntervalHours int    `json:"refreshIntervalHours"`
	MatchWindowMinutes   int    `json:"matchWindowMinutes"`
}

type settingsConnection struct {
	APIBasePath         string   `json:"apiBasePath"`
	Configured          bool     `json:"configured"`
	ListenAddress       string   `json:"listenAddress"`
	AllowedCIDRs        []string `json:"allowedCidrs"`
	RouterOSBaseURL     string   `json:"routerosBaseUrl"`
	RouterOSScheme      string   `json:"routerosScheme"`
	RouterOSHost        string   `json:"routerosHost"`
	RouterOSPort        int      `json:"routerosPort"`
	RouterOSUsername    string   `json:"routerosUsername"`
	RouterOSPasswordSet bool     `json:"routerosPasswordSet"`
}

type settingsCollection struct {
	PollIntervalSeconds         int `json:"pollIntervalSeconds"`
	RealtimePollIntervalSeconds int `json:"realtimePollIntervalSeconds"`
	TerminalPollIntervalSeconds int `json:"terminalPollIntervalSeconds"`
	SampleRetentionHours        int `json:"sampleRetentionHours"`
}

type settingsDiagnostics struct {
	RouterName string    `json:"routerName"`
	Version    string    `json:"version"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

func (s *Server) settingsResponse() settingsResponse {
	cfg := s.configSnapshot()

	var overview serviceOverview
	monitor := s.monitor
	if s.manager != nil {
		monitor, _ = s.manager.Monitor("")
	}
	if monitor != nil {
		snapshot := monitor.Snapshot()
		overview = serviceOverview{
			RouterName: snapshot.Overview.RouterName,
			Version:    snapshot.Overview.Version,
			UpdatedAt:  snapshot.Overview.UpdatedAt,
		}
	}
	scheme, host, port := routerOSConnectionParts(cfg.RouterOS.BaseURL)
	devices := make([]settingsDevice, 0, len(cfg.Devices))
	for _, device := range cfg.Devices {
		deviceScheme, deviceHost, devicePort := routerOSConnectionParts(device.RouterOS.BaseURL)
		_, cleanupAvailable := managedRouterOSAccount(device)
		devices = append(devices, settingsDevice{
			ID: device.ID, Name: device.Name, Enabled: device.Enabled, MonitoringEnabled: device.MonitoringFlag(), Archived: device.Archived,
			Scheme: deviceScheme, Host: deviceHost, Port: devicePort, Username: device.RouterOS.Username,
			PasswordSet:       strings.TrimSpace(device.RouterOS.Password) != "",
			CleanupAvailable:  cleanupAvailable,
			TrafficInterfaces: cloneStrings(device.RouterOS.TrafficInterfaces), TrafficScope: cloneTrafficScope(device.RouterOS.TrafficScope), TerminalCIDRs: cloneStrings(device.RouterOS.TerminalCIDRs), TerminalScope: cloneTerminalScope(device.RouterOS.TerminalScope),
			ProtocolAnalysis: device.ProtocolAnalysis,
			// Keep the retired response shape for older clients, but do not
			// expose its stored runtime settings as active recognition state.
			FeatureLibrary: settingsDeviceFeatureLibrary{},
			MosDNS:         settingsDeviceMosDNS{Enabled: device.MosDNS.Enabled, BaseURL: device.MosDNS.BaseURL, SyncIntervalMinutes: device.MosDNS.SyncIntervalMinutes, MatchWindowMinutes: device.MosDNS.MatchWindowMinutes},
		})
	}
	return settingsResponse{
		Connection: settingsConnection{
			APIBasePath:         "/api",
			Configured:          cfg.RouterOSConfigured(),
			ListenAddress:       cfg.ListenAddress,
			AllowedCIDRs:        cloneStrings(cfg.AllowedCIDRs),
			RouterOSBaseURL:     cfg.RouterOS.BaseURL,
			RouterOSScheme:      scheme,
			RouterOSHost:        host,
			RouterOSPort:        port,
			RouterOSUsername:    cfg.RouterOS.Username,
			RouterOSPasswordSet: strings.TrimSpace(cfg.RouterOS.Password) != "",
		},
		Collection: settingsCollection{
			PollIntervalSeconds:         cfg.PollIntervalSeconds,
			RealtimePollIntervalSeconds: cfg.RealtimePollIntervalSeconds,
			TerminalPollIntervalSeconds: cfg.TerminalPollIntervalSeconds,
			SampleRetentionHours:        cfg.SampleRetentionHours,
		},
		Diagnostics: settingsDiagnostics{
			RouterName: overview.RouterName,
			Version:    overview.Version,
			UpdatedAt:  overview.UpdatedAt,
		},
		Devices: devices,
	}
}

type serviceOverview struct {
	RouterName string
	Version    string
	UpdatedAt  time.Time
}

func (s *Server) monitorFor(request *http.Request) (*service.Monitor, error) {
	if s.manager != nil {
		return s.manager.MonitorForDevices(strings.TrimSpace(request.URL.Query().Get("device")), s.configSnapshot().Devices)
	}
	if s.monitor != nil {
		return s.monitor, nil
	}
	return nil, service.ErrDeviceUnavailable
}

// deviceProtocolAnalysisEnabled resolves the request's device (explicit query
// parameter, else the first monitorable device, mirroring
// MonitorForDevices's fallback) and reports that device's per-device
// recognition master switch.
func (s *Server) deviceProtocolAnalysisEnabled(request *http.Request) bool {
	cfg := s.configSnapshot()
	deviceID := strings.TrimSpace(request.URL.Query().Get("device"))
	if deviceID == "" {
		for _, device := range cfg.Devices {
			if device.CollectEnabled() {
				deviceID = device.ID
				break
			}
		}
	}
	device, found := cfg.Device(deviceID)
	return found && device.ProtocolAnalysis
}

// configRecognitionStatus projects the stored per-device recognition
// configuration without live synchronizer counters (manager unavailable).
func (s *Server) configRecognitionStatus(deviceID string) service.RecognitionStatus {
	device, found := s.configSnapshot().Device(deviceID)
	if !found {
		return service.RecognitionStatus{}
	}
	return service.RecognitionStatus{
		ProtocolAnalysis: device.ProtocolAnalysis,
		MosDNS: service.MosDNSStatus{
			Enabled:             device.MosDNS.Configured(),
			BaseURL:             device.MosDNS.BaseURL,
			SyncIntervalMinutes: device.MosDNS.SyncIntervalMinutes,
			MatchWindowMinutes:  device.MosDNS.MatchWindowMinutes,
		},
	}
}

func (s *Server) deviceStatuses(includeArchived bool) []service.DeviceStatus {
	cfg := s.configSnapshot()
	if s.manager != nil {
		return s.manager.Statuses(includeArchived, cfg.Devices)
	}
	statuses := make([]service.DeviceStatus, 0, len(cfg.Devices))
	for _, device := range cfg.Devices {
		if device.Archived && !includeArchived {
			continue
		}
		status := service.DeviceStatus{ID: device.ID, Name: device.Name, Enabled: device.Enabled, MonitoringEnabled: device.MonitoringFlag(), Archived: device.Archived}
		if s.monitor != nil && device.ID == config.DefaultDeviceID {
			overview := s.monitor.Snapshot().Overview
			status.Healthy = true
			status.RouterName = overview.RouterName
			status.Version = overview.Version
			status.UpdatedAt = overview.UpdatedAt
		}
		statuses = append(statuses, status)
	}
	return statuses
}

type connectionSettingsRequest struct {
	Scheme   string `json:"scheme"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) serveConnectionSettings(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		methodNotAllowed(writer, http.MethodPost)
		return
	}
	writeAPIError(writer, http.StatusGone, "device_api_required", "use the verified device API to save RouterOS connections")
}

type collectionSettingsRequest struct {
	PollIntervalSeconds         int `json:"pollIntervalSeconds"`
	RealtimePollIntervalSeconds int `json:"realtimePollIntervalSeconds"`
	TerminalPollIntervalSeconds int `json:"terminalPollIntervalSeconds"`
	SampleRetentionHours        int `json:"sampleRetentionHours"`
}

type recognitionSettingsRequest struct {
	Devices []recognitionDeviceSettings `json:"devices"`
}

type recognitionDeviceSettings struct {
	ID               string                  `json:"id"`
	ProtocolAnalysis bool                    `json:"protocolAnalysis"`
	MosDNS           recognitionDeviceMosDNS `json:"mosdns"`
}

type recognitionDeviceMosDNS struct {
	Enabled             bool   `json:"enabled"`
	BaseURL             string `json:"baseUrl"`
	SyncIntervalMinutes int    `json:"syncIntervalMinutes"`
	MatchWindowMinutes  int    `json:"matchWindowMinutes"`
}

type deviceSettingsRequest struct {
	Name               string                     `json:"name"`
	Enabled            bool                       `json:"enabled"`
	MonitoringEnabled  *bool                      `json:"monitoringEnabled,omitempty"`
	Scheme             string                     `json:"scheme"`
	Host               string                     `json:"host"`
	Port               int                        `json:"port"`
	Username           string                     `json:"username"`
	Password           string                     `json:"password"`
	TrafficInterfaces  []string                   `json:"trafficInterfaces"`
	TrafficScope       config.TrafficScopeConfig  `json:"trafficScope"`
	TerminalCIDRs      []string                   `json:"terminalCidrs"`
	TerminalScope      config.TerminalScopeConfig `json:"terminalScope"`
	MosDNS             *deviceMosDNSSettings      `json:"mosdns"`
	VerificationToken  string                     `json:"verificationToken"`
	CompleteOnboarding bool                       `json:"completeOnboarding"`
	DeferRestart       bool                       `json:"deferRestart"`
	Confirmation       string                     `json:"confirmation"`
}

type deviceMosDNSSettings struct {
	Enabled             bool   `json:"enabled"`
	BaseURL             string `json:"baseUrl"`
	SyncIntervalMinutes int    `json:"syncIntervalMinutes"`
	MatchWindowMinutes  int    `json:"matchWindowMinutes"`
}

func shouldDeferDeviceRestart(payload deviceSettingsRequest) bool {
	return payload.DeferRestart && !payload.CompleteOnboarding
}

func (s *Server) serveDeviceAPI(writer http.ResponseWriter, request *http.Request) {
	if strings.TrimSpace(s.configSnapshot().Path) == "" {
		writeError(writer, http.StatusBadRequest, "config path is required to save settings")
		return
	}
	if request.URL.Path == "/api/devices" {
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var payload deviceSettingsRequest
		if err := decodeJSONBody(writer, request, &payload); err != nil {
			return
		}
		deferRestart := shouldDeferDeviceRestart(payload)
		s.deviceSaveMu.Lock()
		defer s.deviceSaveMu.Unlock()
		device, consumeTicket, err := s.prepareDevice(request.Context(), uuid.NewString(), payload, nil)
		if err != nil {
			writeDeviceValidationError(writer, err)
			return
		}
		if err := s.saveSettings(func(next *config.Config) {
			device.SortOrder = config.NextDeviceSortOrder(next.Devices)
			next.Devices = append(next.Devices, device)
			config.SortDevicesByDisplayOrder(next.Devices)
		}); err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to save device")
			return
		}
		if consumeTicket {
			s.tickets.consume(payload.VerificationToken)
		}
		if s.auth != nil && payload.CompleteOnboarding {
			if err := s.auth.CompleteOnboarding(request.Context()); err != nil {
				writeAPIError(writer, http.StatusInternalServerError, "setup_completion_failed", "device was saved but setup could not be completed")
				return
			}
		}
		restarting := false
		if !deferRestart {
			restarting = s.applyDeviceRuntime(device.ID)
		}
		writeJSON(writer, http.StatusCreated, map[string]any{"id": device.ID, "restarting": restarting})
		return
	}

	relative := strings.TrimPrefix(request.URL.Path, "/api/devices/")
	parts := strings.Split(relative, "/")

	if len(parts) == 1 && parts[0] == "reorder" {
		if request.Method != http.MethodPut {
			writer.Header().Set("Allow", http.MethodPut)
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.serveDeviceReorder(writer, request)
		return
	}

	deviceID, err := url.PathUnescape(parts[0])
	if err != nil || strings.TrimSpace(deviceID) == "" {
		writeError(writer, http.StatusBadRequest, "invalid device id")
		return
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	var cleanup *routerOSCleanupResponse
	switch {
	case action == "image-transfer":
		s.serveImageTransferSettings(writer, request, deviceID)
		return
	case action == "account-transfer":
		s.serveAccountTransfer(writer, request, deviceID)
		return
	case request.Method == http.MethodGet && action == "cleanup-script":
		cfg := s.configSnapshot()
		device, found := cfg.Device(deviceID)
		if !found {
			writeAPIError(writer, http.StatusNotFound, "device_not_found", "device not found")
			return
		}
		if !device.Archived {
			writeAPIError(writer, http.StatusConflict, "device_not_archived", "archive the device before generating its RouterOS cleanup script")
			return
		}
		value, ok := routerOSCleanupForDevice(device)
		if !ok {
			writeAPIError(writer, http.StatusNotFound, "cleanup_unavailable", "this device was not added with a rosboard-managed RouterOS account")
			return
		}
		writeJSON(writer, http.StatusOK, value)
		return
	case request.Method == http.MethodGet && action == "account":
		cfg := s.configSnapshot()
		device, found := cfg.Device(deviceID)
		if !found {
			writeAPIError(writer, http.StatusNotFound, "device_not_found", "device not found")
			return
		}
		account, err := routeros.NewClient(device.RouterOS.BaseURL, device.RouterOS.Username, device.RouterOS.Password).AccountAccess(request.Context(), device.RouterOS.Username)
		if err != nil {
			writeJSON(writer, http.StatusOK, map[string]any{"username": device.RouterOS.Username, "permission": "unknown", "writeAccess": false, "error": err.Error()})
			return
		}
		permission := "read_only"
		if account.Writable {
			permission = "write"
		}
		writeJSON(writer, http.StatusOK, map[string]any{"username": account.Username, "group": account.Group, "policies": account.Policies, "permission": permission, "writeAccess": account.Writable})
		return
	case request.Method == http.MethodDelete && action == "account":
		s.deviceSaveMu.Lock()
		defer s.deviceSaveMu.Unlock()
		found := false
		if err := s.saveSettings(func(next *config.Config) {
			for index := range next.Devices {
				if next.Devices[index].ID != deviceID {
					continue
				}
				next.Devices[index].Enabled = false
				next.Devices[index].RouterOS.Username = ""
				next.Devices[index].RouterOS.Password = ""
				next.Devices[index].ManagedAccount = nil
				next.Devices[index].ContainerTransfer = nil
				next.Devices[index].ContainerSSHPort = 0
				next.Devices[index].ContainerSSHHostKey = ""
				found = true
				return
			}
		}); err != nil {
			writeAPIError(writer, http.StatusInternalServerError, "save_failed", "failed to remove device account")
			return
		}
		if !found {
			writeAPIError(writer, http.StatusNotFound, "device_not_found", "device not found")
			return
		}
		restarting := s.applyDeviceRuntime(deviceID)
		writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "restarting": restarting})
		return
	case request.Method == http.MethodPut && action == "":
		var payload deviceSettingsRequest
		if err := decodeJSONBody(writer, request, &payload); err != nil {
			return
		}
		deferRestart := shouldDeferDeviceRestart(payload)
		s.deviceSaveMu.Lock()
		defer s.deviceSaveMu.Unlock()
		cfg := s.configSnapshot()
		existing, found := cfg.Device(deviceID)
		if !found {
			writeError(writer, http.StatusNotFound, "device not found")
			return
		}
		device, consumeTicket, err := s.prepareDevice(request.Context(), deviceID, payload, &existing)
		if err != nil {
			writeDeviceValidationError(writer, err)
			return
		}
		found = false
		err = s.saveSettings(func(next *config.Config) {
			for index := range next.Devices {
				if next.Devices[index].ID == deviceID {
					device.Archived = next.Devices[index].Archived
					next.Devices[index] = device
					found = true
					break
				}
			}
			if found {
				config.SortDevicesByDisplayOrder(next.Devices)
			}
		})
		if err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to save device")
			return
		}
		if !found {
			writeError(writer, http.StatusNotFound, "device not found")
			return
		}
		if consumeTicket {
			s.tickets.consume(payload.VerificationToken)
		}
		if s.auth != nil && payload.CompleteOnboarding {
			if err := s.auth.CompleteOnboarding(request.Context()); err != nil {
				writeAPIError(writer, http.StatusInternalServerError, "setup_completion_failed", "device was saved but setup could not be completed")
				return
			}
		}
		if deferRestart {
			writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "id": deviceID, "restarting": false})
			return
		}
	case request.Method == http.MethodDelete && action == "":
		found := false
		err := s.saveSettings(func(next *config.Config) {
			for index := range next.Devices {
				if next.Devices[index].ID == deviceID {
					if value, ok := routerOSCleanupForDevice(next.Devices[index]); ok {
						cleanup = &value
					}
					next.Devices[index].Archived = true
					next.Devices[index].Enabled = false
					found = true
					break
				}
			}
		})
		if err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to archive device")
			return
		}
		if !found {
			writeError(writer, http.StatusNotFound, "device not found")
			return
		}
	case request.Method == http.MethodPost && action == "restore":
		found := false
		err := s.saveSettings(func(next *config.Config) {
			for index := range next.Devices {
				if next.Devices[index].ID == deviceID {
					// Restoring re-joins the device at the end of the current
					// display order instead of reviving a stale position.
					next.Devices[index].Archived = false
					if next.Devices[index].RouterOS.Configured() {
						next.Devices[index].Enabled = true
					}
					next.Devices[index].SortOrder = config.NextDeviceSortOrder(next.Devices)
					found = true
					break
				}
			}
			config.SortDevicesByDisplayOrder(next.Devices)
		})
		if err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to restore device")
			return
		}
		if !found {
			writeError(writer, http.StatusNotFound, "device not found")
			return
		}
	case request.Method == http.MethodDelete && action == "data":
		var payload deviceSettingsRequest
		if err := decodeJSONBody(writer, request, &payload); err != nil {
			return
		}
		s.deviceSaveMu.Lock()
		defer s.deviceSaveMu.Unlock()
		cfg := s.configSnapshot()
		device, found := cfg.Device(deviceID)
		if !found {
			writeError(writer, http.StatusNotFound, "device not found")
			return
		}
		if payload.Confirmation != device.Name {
			writeError(writer, http.StatusBadRequest, "device name confirmation is required")
			return
		}
		if value, ok := routerOSCleanupForDevice(device); ok {
			cleanup = &value
		}
		if s.store == nil {
			writeError(writer, http.StatusServiceUnavailable, "device data store is unavailable")
			return
		}
		if s.policy != nil {
			if gate := s.policy.WriteGate(); gate != nil {
				release, ok := gate.TryAcquire(deviceID)
				if !ok {
					writeAPIError(writer, http.StatusConflict, "device_busy", "该设备有正在执行的策略或容器任务，请等待完成后再删除")
					return
				}
				defer release()
			}
		}
		hotRemoved := false
		if s.runtimeSync != nil && s.runtimeSync.RemoveDevice != nil {
			s.runtimeSync.RemoveDevice(deviceID)
			hotRemoved = true
		}
		if err := s.store.PurgeDevice(request.Context(), deviceID); err != nil {
			if hotRemoved {
				s.applyDeviceRuntime(deviceID)
			}
			writeError(writer, http.StatusInternalServerError, "failed to purge device data")
			return
		}
		s.containers.PurgeDevice(device)
		if err := s.saveSettings(func(next *config.Config) {
			filtered := next.Devices[:0]
			for _, candidate := range next.Devices {
				if candidate.ID != deviceID {
					filtered = append(filtered, candidate)
				}
			}
			next.Devices = filtered
			if len(next.Devices) == 0 {
				next.RouterOS = config.RouterOSConfig{}
			}
		}); err != nil {
			writeError(writer, http.StatusInternalServerError, "device data was purged but settings cleanup failed")
			return
		}
		restarting := false
		if !hotRemoved {
			restarting = s.applyRemoveDeviceRuntime(deviceID)
		}
		response := map[string]any{"ok": true, "restarting": restarting}
		if cleanup != nil {
			response["cleanup"] = cleanup
		}
		writeJSON(writer, http.StatusOK, response)
		return
	default:
		writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	restarting := s.applyDeviceRuntime(deviceID)
	response := map[string]any{"ok": true, "restarting": restarting}
	if cleanup != nil {
		response["cleanup"] = cleanup
	}
	writeJSON(writer, http.StatusOK, response)
}

// serveDeviceReorder persists a user-defined display order for devices. The
// request must list every non-archived device id exactly once in the desired
// order; archived devices keep their relative positions after them. Validation
// and the write happen inside the same config transaction, so a device archived
// concurrently cannot be mistaken for an active one. Only ordering metadata
// changes, so no monitor restart is scheduled.
func (s *Server) serveDeviceReorder(writer http.ResponseWriter, request *http.Request) {
	var payload struct {
		DeviceIDs []string `json:"deviceIds"`
	}
	if err := decodeJSONBody(writer, request, &payload); err != nil {
		return
	}
	seen := make(map[string]bool, len(payload.DeviceIDs))
	for _, id := range payload.DeviceIDs {
		if id == "" {
			writeError(writer, http.StatusBadRequest, "deviceIds must not contain empty ids")
			return
		}
		if seen[id] {
			writeError(writer, http.StatusBadRequest, "deviceIds must not contain duplicates")
			return
		}
		seen[id] = true
	}

	s.deviceSaveMu.Lock()
	defer s.deviceSaveMu.Unlock()
	validationFailed := ""
	err := s.saveSettings(func(next *config.Config) {
		active := make(map[string]config.DeviceConfig, len(next.Devices))
		archived := make([]config.DeviceConfig, 0, len(next.Devices))
		activeCount := 0
		for _, device := range next.Devices {
			if device.Archived || device.ID == "" {
				archived = append(archived, device)
				continue
			}
			active[device.ID] = device
			activeCount++
		}
		if len(payload.DeviceIDs) != activeCount {
			validationFailed = "deviceIds must include every non-archived device exactly once"
			return
		}
		reordered := make([]config.DeviceConfig, 0, len(next.Devices))
		for _, id := range payload.DeviceIDs {
			device, ok := active[id]
			if !ok {
				validationFailed = "deviceIds must include every non-archived device exactly once"
				return
			}
			device.SortOrder = len(reordered) + 1
			reordered = append(reordered, device)
		}
		next.Devices = append(reordered, archived...)
	})
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to reorder devices")
		return
	}
	if validationFailed != "" {
		writeError(writer, http.StatusBadRequest, validationFailed)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "restarting": false})
}

func (s *Server) serveCollectionSettings(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", http.MethodPost)
		writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if strings.TrimSpace(s.configSnapshot().Path) == "" {
		writeError(writer, http.StatusBadRequest, "config path is required to save settings")
		return
	}

	var payload collectionSettingsRequest
	if err := decodeJSONBody(writer, request, &payload); err != nil {
		return
	}
	if payload.PollIntervalSeconds <= 0 || payload.RealtimePollIntervalSeconds <= 0 || payload.TerminalPollIntervalSeconds <= 0 || payload.SampleRetentionHours <= 0 {
		writeError(writer, http.StatusBadRequest, "collection intervals and retention must be positive")
		return
	}

	if err := s.saveSettings(func(next *config.Config) {
		next.PollIntervalSeconds = payload.PollIntervalSeconds
		next.RealtimePollIntervalSeconds = payload.RealtimePollIntervalSeconds
		next.TerminalPollIntervalSeconds = payload.TerminalPollIntervalSeconds
		next.SampleRetentionHours = payload.SampleRetentionHours
	}); err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to save settings")
		return
	}

	restarting := s.applyCollectionRuntime()
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "restarting": restarting})
}

func (s *Server) serveRecognitionSettings(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", http.MethodPost)
		writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if strings.TrimSpace(s.configSnapshot().Path) == "" {
		writeError(writer, http.StatusBadRequest, "config path is required to save settings")
		return
	}

	var payload recognitionSettingsRequest
	if err := decodeJSONBody(writer, request, &payload); err != nil {
		return
	}
	type deviceRecognition struct {
		protocolAnalysis bool
		mosDNS           config.MosDNSConfig
	}
	recognition := make(map[string]deviceRecognition, len(payload.Devices))
	cfg := s.configSnapshot()
	for _, device := range payload.Devices {
		if _, found := cfg.Device(device.ID); !found {
			writeError(writer, http.StatusBadRequest, "unknown device id in recognition settings")
			return
		}
		mosDNS := config.MosDNSConfig{
			Enabled:             device.MosDNS.Enabled,
			BaseURL:             config.NormalizeMosDNSBaseURL(device.MosDNS.BaseURL),
			SyncIntervalMinutes: device.MosDNS.SyncIntervalMinutes,
			MatchWindowMinutes:  device.MosDNS.MatchWindowMinutes,
		}
		if mosDNS.SyncIntervalMinutes == 0 {
			mosDNS.SyncIntervalMinutes = 5
		}
		if mosDNS.MatchWindowMinutes == 0 {
			mosDNS.MatchWindowMinutes = 30
		}
		if mosDNS.Enabled && strings.TrimSpace(mosDNS.BaseURL) == "" {
			writeError(writer, http.StatusBadRequest, "MosDNS 地址不能为空")
			return
		}
		if mosDNS.Configured() && (mosDNS.SyncIntervalMinutes <= 0 || mosDNS.MatchWindowMinutes <= 0) {
			writeError(writer, http.StatusBadRequest, "MosDNS 同步周期和匹配窗口必须为正数")
			return
		}
		recognition[device.ID] = deviceRecognition{
			protocolAnalysis: device.ProtocolAnalysis,
			mosDNS:           mosDNS,
		}
	}

	if err := s.saveSettings(func(next *config.Config) {
		for index := range next.Devices {
			if value, found := recognition[next.Devices[index].ID]; found {
				next.Devices[index].ProtocolAnalysis = value.protocolAnalysis
				next.Devices[index].MosDNS = value.mosDNS
			}
		}
	}); err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to save settings")
		return
	}

	updatedIDs := make([]string, 0, len(recognition))
	for id := range recognition {
		updatedIDs = append(updatedIDs, id)
	}
	restarting := s.applyRecognitionRuntime(updatedIDs)
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "restarting": restarting})
}

func (s *Server) serveRestart(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", http.MethodPost)
		writeError(writer, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.restart == nil {
		writeError(writer, http.StatusServiceUnavailable, "restart is not available")
		return
	}
	s.scheduleRestart()
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "restarting": true})
}

func (s *Server) serveFullReset(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		methodNotAllowed(writer, http.MethodPost)
		return
	}
	if s.store == nil || s.auth == nil {
		writeAPIError(writer, http.StatusServiceUnavailable, "full_reset_unavailable", "full reset is unavailable")
		return
	}
	if strings.TrimSpace(s.configSnapshot().Path) == "" {
		writeAPIError(writer, http.StatusBadRequest, "config_path_required", "config path is required for full reset")
		return
	}
	var payload struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := decodeJSONBody(writer, request, &payload); err != nil {
		return
	}
	if !payload.Confirmed {
		writeAPIError(writer, http.StatusBadRequest, "confirmation_required", "full reset must be confirmed")
		return
	}

	if s.updater != nil {
		if err := s.updater.ClearRecovery(); err != nil {
			writeAPIError(writer, http.StatusInternalServerError, "full_reset_failed", "无法清除更新恢复数据，完整初始化已停止")
			return
		}
	}
	s.deviceSaveMu.Lock()
	defer s.deviceSaveMu.Unlock()
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	previous := s.cfg
	if err := os.Remove(previous.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		writeAPIError(writer, http.StatusInternalServerError, "full_reset_failed", "failed to remove configuration")
		return
	}
	if err := s.store.ResetAll(request.Context()); err != nil {
		if restoreErr := config.Save(previous.Path, previous); restoreErr != nil {
			writeAPIError(writer, http.StatusInternalServerError, "full_reset_failed", "full reset failed and device settings could not be restored")
			return
		}
		writeAPIError(writer, http.StatusInternalServerError, "full_reset_failed", "full reset failed; configuration was restored")
		return
	}
	resetConfig, err := config.Load(previous.Path)
	if err != nil {
		writeAPIError(writer, http.StatusInternalServerError, "full_reset_failed", "data was reset but default configuration could not be loaded")
		return
	}
	s.cfg = resetConfig
	if s.restart != nil {
		_ = s.store.Close()
		s.scheduleRestart()
	}
	s.tickets.clear()
	s.provisioning.clear()
	s.clearSessionCookie(writer, request)
}

func (s *Server) saveSettings(update func(*config.Config)) error {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	next := s.cfg
	next.AllowedCIDRs = cloneStrings(s.cfg.AllowedCIDRs)
	next.TrustedProxyCIDRs = s.cfg.TrustedProxyCIDRs.Clone()
	next.RouterOS.TrafficInterfaces = cloneStrings(s.cfg.RouterOS.TrafficInterfaces)
	next.RouterOS.TrafficScope = cloneTrafficScope(s.cfg.RouterOS.TrafficScope)
	next.RouterOS.TerminalCIDRs = cloneStrings(s.cfg.RouterOS.TerminalCIDRs)
	next.RouterOS.TerminalScope = cloneTerminalScope(s.cfg.RouterOS.TerminalScope)
	next.Devices = append([]config.DeviceConfig(nil), s.cfg.Devices...)
	for index := range next.Devices {
		if s.cfg.Devices[index].MonitoringEnabled != nil {
			next.Devices[index].MonitoringEnabled = config.BoolPtr(*s.cfg.Devices[index].MonitoringEnabled)
		}
		if s.cfg.Devices[index].ManagedAccount != nil {
			managed := *s.cfg.Devices[index].ManagedAccount
			next.Devices[index].ManagedAccount = &managed
		}
		if s.cfg.Devices[index].ContainerTransfer != nil {
			transfer := *s.cfg.Devices[index].ContainerTransfer
			next.Devices[index].ContainerTransfer = &transfer
		}
		next.Devices[index].RouterOS.TrafficInterfaces = cloneStrings(s.cfg.Devices[index].RouterOS.TrafficInterfaces)
		next.Devices[index].RouterOS.TrafficScope = cloneTrafficScope(s.cfg.Devices[index].RouterOS.TrafficScope)
		next.Devices[index].RouterOS.TerminalCIDRs = cloneStrings(s.cfg.Devices[index].RouterOS.TerminalCIDRs)
		next.Devices[index].RouterOS.TerminalScope = cloneTerminalScope(s.cfg.Devices[index].RouterOS.TerminalScope)
	}
	update(&next)
	if err := config.Save(next.Path, next); err != nil {
		return err
	}
	s.cfg = next
	return nil
}

func (s *Server) scheduleRestart() {
	if s.restart == nil || !s.restartPending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		s.restart()
	}()
}

func cleanStrings(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func parseTrafficWindow(value string) (string, time.Duration, time.Duration, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "5m", "5min":
		return "5m", 5 * time.Minute, time.Second, true
	case "1h":
		return "1h", time.Hour, 10 * time.Second, true
	case "6h":
		return "6h", 6 * time.Hour, time.Minute, true
	case "24h":
		return "24h", 24 * time.Hour, 4 * time.Minute, true
	default:
		return "", 0, 0, false
	}
}

func routerOSBaseURL(payload connectionSettingsRequest) (string, error) {
	if strings.TrimSpace(payload.Username) == "" {
		return "", errors.New("username is required")
	}
	if payload.Password == "" {
		return "", errors.New("password is required")
	}
	return normalizedRouterOSURL(payload.Scheme, payload.Host, payload.Port)
}

func normalizedRouterOSURL(rawScheme, rawHost string, rawPort int) (string, error) {
	scheme := strings.ToLower(strings.TrimSpace(rawScheme))
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "https" {
		return "", errors.New("scheme must be http or https")
	}
	host := strings.TrimSpace(rawHost)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSpace(host[1 : len(host)-1])
	}
	if host == "" {
		return "", errors.New("host is required")
	}
	port := rawPort
	if port == 0 {
		port = defaultRouterOSRESTPort(scheme)
	}
	if port < 1 || port > 65535 {
		return "", errors.New("port must be between 1 and 65535")
	}
	return (&url.URL{Scheme: scheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}).String(), nil
}

func routerOSConnectionParts(baseURL string) (string, string, int) {
	value := strings.TrimSpace(baseURL)
	if value == "" {
		return "http", "10.0.0.1", 80
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" {
		parsed, _ = url.Parse("http://" + value)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" {
		scheme = "http"
	}
	host := parsed.Hostname()
	if host == "" {
		host = strings.Trim(parsed.Path, "/")
	}
	port := defaultRouterOSRESTPort(scheme)
	if parsed.Port() != "" {
		if parsedPort, err := strconv.Atoi(parsed.Port()); err == nil {
			port = parsedPort
		}
	}
	return scheme, host, port
}

func defaultRouterOSRESTPort(scheme string) int {
	if scheme == "https" {
		return 443
	}
	return 80
}

func cloneTrafficScope(scope config.TrafficScopeConfig) config.TrafficScopeConfig {
	scope.IncludeInterfaces = cloneStrings(scope.IncludeInterfaces)
	scope.ExcludeInterfaces = cloneStrings(scope.ExcludeInterfaces)
	return scope
}

func cloneTerminalScope(scope config.TerminalScopeConfig) config.TerminalScopeConfig {
	scope.IncludeInterfaces = cloneStrings(scope.IncludeInterfaces)
	scope.ExcludeInterfaces = cloneStrings(scope.ExcludeInterfaces)
	scope.IncludeCIDRs = cloneStrings(scope.IncludeCIDRs)
	scope.ExcludeCIDRs = cloneStrings(scope.ExcludeCIDRs)
	return scope
}

func cloneStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	return append([]string(nil), values...)
}

func parseWindow(value string) time.Duration {
	switch value {
	case "5m", "5min":
		return 5 * time.Minute
	case "6h":
		return 6 * time.Hour
	case "24h":
		return 24 * time.Hour
	case "1d":
		return 24 * time.Hour
	case "1w":
		return 7 * 24 * time.Hour
	case "1m":
		return 31 * 24 * time.Hour
	default:
		return time.Hour
	}
}

func loadWindowBucket(value string) time.Duration {
	switch value {
	case "24h", "1d":
		return 4 * time.Minute
	case "1w":
		return 30 * time.Minute
	case "1m":
		return 3 * time.Hour
	default:
		return time.Minute
	}
}

func (s *Server) serveTerminalAPI(writer http.ResponseWriter, request *http.Request, monitor *service.Monitor) {
	trimmed := strings.TrimPrefix(request.URL.Path, "/api/terminals/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(writer, http.StatusNotFound, "not found")
		return
	}

	terminalID, err := url.PathUnescape(parts[0])
	if err != nil {
		writeError(writer, http.StatusBadRequest, "invalid terminal id")
		return
	}

	if len(parts) == 1 && request.Method == http.MethodGet {
		detail, ok := monitor.TerminalDetail(terminalID)
		if !ok {
			writeError(writer, http.StatusNotFound, "terminal not found")
			return
		}
		writeJSON(writer, http.StatusOK, detail)
		return
	}

	if len(parts) == 2 && parts[1] == "metadata" && request.Method == http.MethodPost {
		var payload struct {
			CustomName *string `json:"customName"`
		}
		request.Body = http.MaxBytesReader(writer, request.Body, 64<<10)
		decoder := json.NewDecoder(request.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&payload); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid json body")
			return
		}
		if payload.CustomName == nil {
			writeError(writer, http.StatusBadRequest, "device name is required")
			return
		}
		customName := strings.TrimSpace(*payload.CustomName)
		if utf8.RuneCountInString(customName) > 100 {
			writeError(writer, http.StatusBadRequest, "device name is too long")
			return
		}
		detail, err := monitor.UpdateTerminalMetadata(request.Context(), terminalID, customName)
		if errors.Is(err, store.ErrTerminalNotFound) {
			writeError(writer, http.StatusNotFound, "terminal not found")
			return
		}
		if err != nil {
			writeError(writer, http.StatusInternalServerError, "failed to update terminal metadata")
			return
		}
		writeJSON(writer, http.StatusOK, detail)
		return
	}

	writeError(writer, http.StatusNotFound, "not found")
}

func (s *Server) serveApp(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("X-Frame-Options", "DENY")
	writer.Header().Set("Referrer-Policy", "same-origin")

	cleanPath := path.Clean(strings.TrimPrefix(request.URL.Path, "/"))
	if cleanPath == "." || cleanPath == "/" {
		cleanPath = "index.html"
	}

	if _, err := fs.Stat(s.assets, cleanPath); err == nil {
		if strings.HasPrefix(cleanPath, "assets/") {
			writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else if cleanPath == "index.html" {
			writer.Header().Set("Cache-Control", "no-cache")
		}
		s.fileServer.ServeHTTP(writer, request)
		return
	}

	index, err := fs.ReadFile(s.assets, "index.html")
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "frontend assets unavailable")
		return
	}
	writer.Header().Set("Cache-Control", "no-cache")
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(index)
}

func (s *Server) allowed(request *http.Request) bool {
	if len(s.allowedCIDRs) == 0 {
		return true
	}
	ip := requestRemoteIP(request)
	if ip == nil {
		return false
	}
	for _, network := range s.allowedCIDRs {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) trustedProxy(request *http.Request) bool {
	if s.trustAllProxies {
		return true
	}
	if len(s.trustedProxyCIDRs) == 0 {
		return false
	}
	ip := requestRemoteIP(request)
	if ip == nil {
		return false
	}
	for _, network := range s.trustedProxyCIDRs {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) trustedProxyOrigin(request *http.Request) bool {
	if !s.trustedProxy(request) {
		return false
	}
	// Trust-all is also used for mixed deployments where users may reach the
	// panel directly over the LAN. Without forwarding headers, use the direct
	// request scheme and Host instead of treating the LAN client as a proxy.
	if s.trustAllProxies && !hasForwardedOriginHeaders(request) {
		return false
	}
	return true
}

func requestRemoteIP(request *http.Request) net.IP {
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		host = request.RemoteAddr
	}
	return net.ParseIP(host)
}

func parseCIDRs(values []string) []*net.IPNet {
	result := make([]*net.IPNet, 0, len(values))
	for _, value := range values {
		_, network, err := net.ParseCIDR(strings.TrimSpace(value))
		if err == nil {
			result = append(result, network)
		}
	}
	return result
}

func writeJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(payload)
}

func writeError(writer http.ResponseWriter, status int, message string) {
	writeJSON(writer, status, map[string]string{"error": message})
}

func (s *Server) configSnapshot() config.Config {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

func writePolicyError(writer http.ResponseWriter, status int, code, message string, details any) {
	if details == nil {
		details = map[string]any{}
	}
	writeJSON(writer, status, map[string]any{"code": code, "error": message, "details": details})
}
