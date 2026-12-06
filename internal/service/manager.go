package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"reflect"
	"sort"
	"sync"
	"time"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/applicationpreset"
	"rosboard/internal/config"
	"rosboard/internal/routeros"
	"rosboard/internal/store"
)

var (
	ErrDeviceNotFound    = errors.New("device not found")
	ErrDeviceUnavailable = errors.New("device is unavailable")
)

type DeviceStatus struct {
	ID                string        `json:"id"`
	Name              string        `json:"name"`
	Enabled           bool          `json:"enabled"`
	MonitoringEnabled bool          `json:"monitoringEnabled"`
	Archived          bool          `json:"archived"`
	Healthy           bool          `json:"healthy"`
	Error             string        `json:"error,omitempty"`
	RouterName        string        `json:"routerName"`
	Version           string        `json:"version"`
	UpdatedAt         time.Time     `json:"updatedAt"`
	SortOrder         int           `json:"-"`
	MosDNS            *MosDNSStatus `json:"mosdns,omitempty"`
}

// SnapshotStaleAfter is the freshness boundary used when a cached monitor
// snapshot is considered offline by the fleet view and diagnostics.
const SnapshotStaleAfter = 90 * time.Second

const fleetSnapshotStaleAfter = SnapshotStaleAfter

const (
	initialMonitorRetryDelay = 30 * time.Second
	maxMonitorRetryDelay     = 5 * time.Minute
)

type FleetOverview struct {
	TotalDevices       int                  `json:"totalDevices"`
	OnlineDevices      int                  `json:"onlineDevices"`
	OfflineDevices     int                  `json:"offlineDevices"`
	AlertDevices       int                  `json:"alertDevices"`
	Devices            []FleetDevice        `json:"devices"`
	ManagedOnlyDevices []FleetManagedDevice `json:"managedOnlyDevices"`
}

type FleetManagedDevice struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Address   string `json:"address"`
	SortOrder int    `json:"-"`
}

type FleetDevice struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	State             string    `json:"state"`
	Alerting          bool      `json:"alerting"`
	Error             string    `json:"error,omitempty"`
	RouterName        string    `json:"routerName"`
	Platform          string    `json:"platform"`
	BoardName         string    `json:"boardName"`
	Version           string    `json:"version"`
	Address           string    `json:"address"`
	CPULoadPercent    int64     `json:"cpuLoadPercent"`
	MemoryUsedPercent float64   `json:"memoryUsedPercent"`
	UploadBps         float64   `json:"uploadBps"`
	DownloadBps       float64   `json:"downloadBps"`
	TerminalCount     int       `json:"terminalCount"`
	TerminalOnline    int       `json:"terminalOnline"`
	TerminalInactive  int       `json:"terminalInactive"`
	TerminalOffline   int       `json:"terminalOffline"`
	ConnectionCount   int       `json:"connectionCount"`
	ConnectionTCP     int       `json:"connectionTCP"`
	ConnectionUDP     int       `json:"connectionUDP"`
	ConnectionOther   int       `json:"connectionOther"`
	Uptime            string    `json:"uptime"`
	UpdatedAt         time.Time `json:"updatedAt"`
	SortOrder         int       `json:"-"`
}

type managedMonitor struct {
	device               config.DeviceConfig
	monitor              *Monitor
	mosdns               *MosDNSSynchronizer
	mosdnsInitErr        string
	mosdnsRetentionHours int
	monitorCancel        context.CancelFunc
	mosdnsCancel         context.CancelFunc
	started              bool
	err                  string
}

func cancelFuncs(cancels ...context.CancelFunc) {
	for _, cancel := range cancels {
		if cancel != nil {
			cancel()
		}
	}
}

type MonitorManager struct {
	mu               sync.RWMutex
	runCtx           context.Context
	items            map[string]*managedMonitor
	order            []string
	logger           *log.Logger
	storage          *store.Store
	onDemandMu       sync.Mutex
	onDemandCache    map[string]onDemandSnapshot
	onDemandInflight map[string]*onDemandCall
	onDemandGen      map[string]uint64
}

func NewMonitorManager(cfg config.Config, storage *store.Store, logger *log.Logger) (*MonitorManager, error) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	manager := &MonitorManager{
		items:            make(map[string]*managedMonitor),
		logger:           logger,
		storage:          storage,
		onDemandCache:    make(map[string]onDemandSnapshot),
		onDemandInflight: make(map[string]*onDemandCall),
		onDemandGen:      make(map[string]uint64),
	}
	for _, device := range cfg.Devices {
		if device.Archived {
			continue
		}
		item, err := manager.buildManagedItem(cfg, device, nil, true)
		if err != nil {
			return nil, err
		}
		manager.items[device.ID] = item
		manager.order = append(manager.order, device.ID)
	}
	return manager, nil
}

func (m *MonitorManager) buildManagedItem(cfg config.Config, device config.DeviceConfig, prevMonitor *Monitor, buildMosDNS bool) (*managedMonitor, error) {
	item := &managedMonitor{device: device}
	if device.CollectEnabled() {
		deviceConfig := cfg
		deviceConfig.RouterOS = device.RouterOS
		deviceConfig.ProtocolAnalysis = config.ProtocolAnalysisConfig{Enabled: device.ProtocolAnalysis}
		client := routeros.NewClient(device.RouterOS.BaseURL, device.RouterOS.Username, device.RouterOS.Password)
		deviceStore, err := m.storage.OpenDevice(device.ID)
		if err != nil {
			return nil, fmt.Errorf("open store for device %s: %w", device.ID, err)
		}
		item.monitor = NewMonitor(deviceConfig, client, deviceStore, m.logger)
		if prevMonitor != nil {
			item.monitor.SeedFrom(prevMonitor)
		}
		if device.ProtocolAnalysis && device.MosDNS.Configured() {
			item.monitor.SetApplicationResolver(NewApplicationResolverWithRegistry(deviceStore, applicationpreset.Default(), true, device.MosDNS.MatchWindowMinutes))
		}
		if buildMosDNS && device.MosDNS.Configured() {
			item.mosdnsRetentionHours = cfg.SampleRetentionHours
			mosdns, err := NewMosDNSSynchronizer(device.MosDNS, deviceStore, m.logger, cfg.SampleRetentionHours)
			if err != nil {
				item.mosdnsInitErr = err.Error()
				if m.logger != nil {
					m.logger.Printf("device %s MosDNS sync disabled: %v", device.ID, err)
				}
			} else {
				item.mosdns = mosdns
			}
		}
	}
	return item, nil
}

func deviceRuntimeUnchanged(a, b config.DeviceConfig) bool {
	return a.Enabled == b.Enabled &&
		a.MonitoringFlag() == b.MonitoringFlag() &&
		a.Archived == b.Archived &&
		a.ProtocolAnalysis == b.ProtocolAnalysis &&
		reflect.DeepEqual(a.RouterOS, b.RouterOS) &&
		reflect.DeepEqual(a.MosDNS, b.MosDNS)
}

func (m *MonitorManager) Start(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	items := make([]*managedMonitor, 0, len(m.items))
	for _, id := range m.order {
		if item := m.items[id]; item != nil {
			items = append(items, item)
		}
	}
	m.mu.Unlock()

	var wait sync.WaitGroup
	for _, item := range items {
		var monCtx context.Context
		var monCancel context.CancelFunc
		if item.monitor != nil {
			monCtx, monCancel = context.WithCancel(ctx)
		}
		var mosCtx context.Context
		var mosCancel context.CancelFunc
		if item.mosdns != nil {
			mosCtx, mosCancel = context.WithCancel(ctx)
		}
		m.mu.Lock()
		if m.items[item.device.ID] != item {
			m.mu.Unlock()
			cancelFuncs(monCancel, mosCancel)
			continue
		}
		item.monitorCancel = monCancel
		item.mosdnsCancel = mosCancel
		m.mu.Unlock()

		if mosCtx != nil {
			go item.mosdns.Start(mosCtx)
		}
		if monCtx == nil {
			continue
		}
		wait.Add(1)
		go func(item *managedMonitor, monCtx context.Context) {
			defer wait.Done()
			if err := m.startMonitor(monCtx, item, true); err != nil && monCtx.Err() == nil {
				go m.retryMonitor(monCtx, item)
			}
		}(item, monCtx)
	}
	wait.Wait()
}

func (m *MonitorManager) launchItemAsync(item *managedMonitor, waitPhase bool, startMosDNS bool) {
	m.mu.Lock()
	rootCtx := m.runCtx
	if rootCtx == nil || rootCtx.Err() != nil || m.items[item.device.ID] != item {
		m.mu.Unlock()
		return
	}
	var monCtx context.Context
	if item.monitor != nil {
		var monCancel context.CancelFunc
		monCtx, monCancel = context.WithCancel(rootCtx)
		item.monitorCancel = monCancel
	}
	var mosCtx context.Context
	if startMosDNS && item.mosdns != nil {
		var mosCancel context.CancelFunc
		mosCtx, mosCancel = context.WithCancel(rootCtx)
		item.mosdnsCancel = mosCancel
	}
	m.mu.Unlock()

	if mosCtx != nil {
		go item.mosdns.Start(mosCtx)
	}
	if monCtx == nil {
		return
	}
	// Mark viewer active so hot-reloaded monitors immediately switch to fast
	// polling while the user is looking at the settings/dashboard.
	item.monitor.ViewerHeartbeat()
	go func() {
		if err := m.startMonitor(monCtx, item, waitPhase); err != nil && monCtx.Err() == nil {
			go m.retryMonitor(monCtx, item)
		}
	}()
}

// ReconcileDevice hot-reloads a single device's monitor and MosDNS lifecycle
// without restarting the process or disturbing other devices.
func (m *MonitorManager) ReconcileDevice(cfg config.Config, device config.DeviceConfig) error {
	if m == nil {
		return nil
	}
	m.invalidateOnDemand(device.ID)
	if device.Archived {
		m.RemoveDevice(device.ID)
		return nil
	}

	m.mu.Lock()
	existing := m.items[device.ID]
	if existing != nil && deviceRuntimeUnchanged(existing.device, device) &&
		(!device.CollectEnabled() || (existing.monitor != nil && existing.started && existing.err == "")) {
		existing.device = device
		m.mu.Unlock()
		return nil
	}
	var prevMonitor *Monitor
	prevStarted := false
	if device.CollectEnabled() && existing != nil && existing.monitor != nil && existing.device.RouterOS.BaseURL == device.RouterOS.BaseURL {
		if !existing.monitor.Snapshot().Overview.UpdatedAt.IsZero() {
			prevMonitor = existing.monitor
			prevStarted = existing.started
		}
	}
	m.mu.Unlock()

	nextItem, err := m.buildManagedItem(cfg, device, prevMonitor, true)
	if err != nil {
		return err
	}
	if nextItem.monitor != nil && prevMonitor != nil {
		nextItem.started = prevStarted
	}

	var oldMonitorCancel, oldMosDNSCancel context.CancelFunc
	m.mu.Lock()
	if cur := m.items[device.ID]; cur != nil {
		oldMonitorCancel = cur.monitorCancel
		oldMosDNSCancel = cur.mosdnsCancel
	} else {
		m.order = append(m.order, device.ID)
	}
	m.items[device.ID] = nextItem
	m.mu.Unlock()

	cancelFuncs(oldMonitorCancel, oldMosDNSCancel)
	m.launchItemAsync(nextItem, false, true)
	return nil
}

// RemoveDevice stops and removes a single device from the live monitor manager.
func (m *MonitorManager) RemoveDevice(deviceID string) {
	if m == nil {
		return
	}
	m.invalidateOnDemand(deviceID)
	var oldMonitorCancel, oldMosDNSCancel context.CancelFunc
	m.mu.Lock()
	if item := m.items[deviceID]; item != nil {
		oldMonitorCancel = item.monitorCancel
		oldMosDNSCancel = item.mosdnsCancel
		delete(m.items, deviceID)
	}
	for i, id := range m.order {
		if id == deviceID {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	cancelFuncs(oldMonitorCancel, oldMosDNSCancel)
}

// ReloadCollection hot-reloads global polling intervals and retention settings
// across all collecting devices while preserving their warm in-memory state
// and keeping running MosDNS synchronizers undisturbed when retention is unchanged.
func (m *MonitorManager) ReloadCollection(cfg config.Config) error {
	if m == nil {
		return nil
	}
	for _, device := range cfg.Devices {
		if device.Archived || !device.CollectEnabled() {
			continue
		}
		m.mu.RLock()
		existing := m.items[device.ID]
		var prevMonitor *Monitor
		prevStarted := false
		reuseMosDNS := false
		if existing != nil {
			if existing.monitor != nil && !existing.monitor.Snapshot().Overview.UpdatedAt.IsZero() {
				prevMonitor = existing.monitor
				prevStarted = existing.started
			}
			reuseMosDNS = existing.mosdns != nil &&
				device.MosDNS.Configured() &&
				existing.mosdnsRetentionHours == cfg.SampleRetentionHours &&
				reflect.DeepEqual(existing.device.MosDNS, device.MosDNS)
		}
		m.mu.RUnlock()

		nextItem, err := m.buildManagedItem(cfg, device, prevMonitor, !reuseMosDNS)
		if err != nil {
			return err
		}
		if prevMonitor != nil && nextItem.monitor != nil {
			nextItem.started = prevStarted
		}

		var oldMonitorCancel, oldMosDNSCancel context.CancelFunc
		startMosDNS := !reuseMosDNS
		needRebuildMosDNS := false

		m.mu.Lock()
		cur := m.items[device.ID]
		if cur != nil {
			oldMonitorCancel = cur.monitorCancel
			if reuseMosDNS {
				if cur == existing {
					nextItem.mosdns = cur.mosdns
					nextItem.mosdnsInitErr = cur.mosdnsInitErr
					nextItem.mosdnsRetentionHours = cur.mosdnsRetentionHours
					nextItem.mosdnsCancel = cur.mosdnsCancel
					cur.mosdnsCancel = nil
					if m.runCtx != nil && nextItem.mosdnsCancel == nil {
						startMosDNS = true
					}
				} else {
					needRebuildMosDNS = true
				}
			} else {
				oldMosDNSCancel = cur.mosdnsCancel
			}
		} else if reuseMosDNS {
			needRebuildMosDNS = true
		} else {
			m.order = append(m.order, device.ID)
		}
		if !needRebuildMosDNS {
			m.items[device.ID] = nextItem
		}
		m.mu.Unlock()

		if needRebuildMosDNS {
			nextItem, err = m.buildManagedItem(cfg, device, prevMonitor, true)
			if err != nil {
				return err
			}
			if prevMonitor != nil && nextItem.monitor != nil {
				nextItem.started = prevStarted
			}
			startMosDNS = true
			m.mu.Lock()
			if cur := m.items[device.ID]; cur != nil {
				oldMonitorCancel = cur.monitorCancel
				oldMosDNSCancel = cur.mosdnsCancel
			} else {
				m.order = append(m.order, device.ID)
			}
			m.items[device.ID] = nextItem
			m.mu.Unlock()
		}

		cancelFuncs(oldMonitorCancel, oldMosDNSCancel)
		m.launchItemAsync(nextItem, false, startMosDNS)
	}
	return nil
}

func (m *MonitorManager) invalidateOnDemand(deviceID string) {
	m.onDemandMu.Lock()
	delete(m.onDemandCache, deviceID)
	if m.onDemandInflight != nil {
		delete(m.onDemandInflight, deviceID)
	}
	if m.onDemandGen == nil {
		m.onDemandGen = make(map[string]uint64)
	}
	m.onDemandGen[deviceID]++
	m.onDemandMu.Unlock()
}

// MosDNSStatus reports the per-device MosDNS recognition status. Devices
// without their own MosDNS configuration report an empty status.
func (m *MonitorManager) MosDNSStatus(deviceID string) MosDNSStatus {
	if m == nil {
		return MosDNSStatus{}
	}
	m.mu.RLock()
	item := m.items[deviceID]
	if item == nil {
		m.mu.RUnlock()
		return MosDNSStatus{}
	}
	mosdns := item.mosdns
	mosdnsCfg := item.device.MosDNS
	mosdnsInitErr := item.mosdnsInitErr
	m.mu.RUnlock()
	if mosdns != nil {
		return mosdns.Status()
	}
	return MosDNSStatus{
		Enabled:             mosdnsCfg.Configured(),
		BaseURL:             mosdnsCfg.BaseURL,
		SyncIntervalMinutes: mosdnsCfg.SyncIntervalMinutes,
		MatchWindowMinutes:  mosdnsCfg.MatchWindowMinutes,
		LastError:           mosdnsInitErr,
	}
}

type RecognitionStatus struct {
	ProtocolAnalysis bool         `json:"protocolAnalysis"`
	MosDNS           MosDNSStatus `json:"mosdns"`
}

// RecognitionStatus reports the per-device protocol analysis and MosDNS state.
// Devices without configured monitors report the stored configuration only.
func (m *MonitorManager) RecognitionStatus(deviceID string) RecognitionStatus {
	if m == nil {
		return RecognitionStatus{}
	}
	m.mu.RLock()
	item := m.items[deviceID]
	if item == nil {
		m.mu.RUnlock()
		return RecognitionStatus{}
	}
	protocolAnalysis := item.device.ProtocolAnalysis
	mosdns := item.mosdns
	mosdnsCfg := item.device.MosDNS
	mosdnsInitErr := item.mosdnsInitErr
	m.mu.RUnlock()
	status := RecognitionStatus{ProtocolAnalysis: protocolAnalysis}
	if mosdns != nil {
		status.MosDNS = mosdns.Status()
	} else {
		status.MosDNS = MosDNSStatus{
			Enabled:             mosdnsCfg.Configured(),
			BaseURL:             mosdnsCfg.BaseURL,
			SyncIntervalMinutes: mosdnsCfg.SyncIntervalMinutes,
			MatchWindowMinutes:  mosdnsCfg.MatchWindowMinutes,
			LastError:           mosdnsInitErr,
		}
	}
	return status
}

func (m *MonitorManager) startMonitor(ctx context.Context, item *managedMonitor, waitPhase bool) error {
	m.mu.RLock()
	deviceID := item.device.ID
	m.mu.RUnlock()
	if waitPhase {
		if err := waitForDevicePhase(ctx, deviceID); err != nil {
			return err
		}
	}
	err := item.monitor.Start(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.items[deviceID] != item {
		return nil
	}
	if err != nil {
		item.started = false
		item.err = err.Error()
		if m.logger != nil {
			m.logger.Printf("device %s monitor start failed: %v", deviceID, err)
		}
		return err
	}
	item.started = true
	item.err = ""
	return nil
}

func waitForDevicePhase(ctx context.Context, deviceID string) error {
	delay := deviceSchedulePhase(deviceID)
	if delay == 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func deviceSchedulePhase(deviceID string) time.Duration {
	var phase uint32
	for _, character := range deviceID {
		phase = phase*33 + uint32(character)
	}
	// Light sub-2s stagger prevents synchronized bursts on cold start without
	// making users wait 10-19s for the initial snapshot.
	return time.Duration(phase%10) * 150 * time.Millisecond
}

func (m *MonitorManager) retryMonitor(ctx context.Context, item *managedMonitor) {
	delay := initialMonitorRetryDelay
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if err := m.startMonitor(ctx, item, false); err == nil {
				return
			}
			delay = nextMonitorRetryDelay(delay)
		}
	}
}

func nextMonitorRetryDelay(delay time.Duration) time.Duration {
	if delay >= maxMonitorRetryDelay {
		return maxMonitorRetryDelay
	}
	next := delay * 2
	if next > maxMonitorRetryDelay {
		return maxMonitorRetryDelay
	}
	return next
}

func (m *MonitorManager) Monitor(deviceID string) (*Monitor, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if deviceID == "" {
		deviceID = m.defaultIDLocked()
	}
	item, ok := m.items[deviceID]
	if !ok {
		return nil, ErrDeviceNotFound
	}
	if !item.device.Enabled || item.monitor == nil {
		return nil, ErrDeviceUnavailable
	}
	return item.monitor, nil
}

// MonitorForDevices resolves the monitor for deviceID, falling back to the
// first enabled device in the caller's current configuration order when no
// device is requested. This keeps the "first device" default consistent with
// a reordered config without restarting the manager.
func (m *MonitorManager) MonitorForDevices(deviceID string, configured []config.DeviceConfig) (*Monitor, error) {
	if deviceID == "" {
		m.mu.RLock()
		for _, device := range configured {
			if device.Archived {
				continue
			}
			if item := m.items[device.ID]; item != nil && item.device.Enabled && item.monitor != nil {
				deviceID = device.ID
				break
			}
		}
		m.mu.RUnlock()
	}
	return m.Monitor(deviceID)
}

func (m *MonitorManager) DefaultDeviceID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.defaultIDLocked()
}

func (m *MonitorManager) defaultIDLocked() string {
	for _, id := range m.order {
		if item := m.items[id]; item != nil && item.device.Enabled && item.monitor != nil {
			return id
		}
	}
	return ""
}

func (m *MonitorManager) ViewerHeartbeat() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var latest time.Time
	for _, item := range m.items {
		if item.monitor == nil {
			continue
		}
		if until := item.monitor.ViewerHeartbeat(); until.After(latest) {
			latest = until
		}
	}
	return latest
}

func (m *MonitorManager) Statuses(includeArchived bool, configured []config.DeviceConfig) []DeviceStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]DeviceStatus, 0, len(configured))
	for _, device := range configured {
		if device.Archived && !includeArchived {
			continue
		}
		status := DeviceStatus{
			ID:                device.ID,
			Name:              device.Name,
			Enabled:           device.Enabled,
			MonitoringEnabled: device.MonitoringFlag(),
			Archived:          device.Archived,
			SortOrder:         device.SortOrder,
		}
		if item := m.items[device.ID]; item != nil {
			status.Healthy = item.monitor != nil && item.started
			status.Error = item.err
			if item.monitor != nil {
				overview := item.monitor.Snapshot().Overview
				status.RouterName = overview.RouterName
				status.Version = overview.Version
				status.UpdatedAt = overview.UpdatedAt
			}
			mosStatus := MosDNSStatus{
				Enabled:             device.MosDNS.Configured(),
				BaseURL:             device.MosDNS.BaseURL,
				SyncIntervalMinutes: device.MosDNS.SyncIntervalMinutes,
				MatchWindowMinutes:  device.MosDNS.MatchWindowMinutes,
				LastError:           item.mosdnsInitErr,
			}
			if item.mosdns != nil {
				mosStatus = item.mosdns.Status()
			}
			status.MosDNS = &mosStatus
		}
		result = append(result, status)
	}
	sort.SliceStable(result, func(i, j int) bool {
		return config.DisplayOrderLess(result[i].SortOrder, result[i].Name, result[j].SortOrder, result[j].Name)
	})
	return result
}

// FleetOverview builds the fleet grid from the caller's current device
// configuration so a reordered config is reflected without restarting the
// manager; per-device state still comes from the cached monitors.
func (m *MonitorManager) FleetOverview(now time.Time, configured []config.DeviceConfig) FleetOverview {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := FleetOverview{
		Devices:            make([]FleetDevice, 0, len(configured)),
		ManagedOnlyDevices: make([]FleetManagedDevice, 0),
	}
	for _, deviceConfig := range configured {
		if deviceConfig.Archived {
			continue
		}
		item := m.items[deviceConfig.ID]
		if item == nil || !item.device.Enabled {
			continue
		}
		address := ""
		if endpoint, err := url.Parse(item.device.RouterOS.BaseURL); err == nil {
			address = endpoint.Hostname()
		}
		if !item.device.MonitoringFlag() {
			result.ManagedOnlyDevices = append(result.ManagedOnlyDevices, FleetManagedDevice{
				ID:        deviceConfig.ID,
				Name:      deviceConfig.Name,
				Address:   address,
				SortOrder: deviceConfig.SortOrder,
			})
			continue
		}
		device := FleetDevice{ID: deviceConfig.ID, Name: deviceConfig.Name, State: "offline", Error: item.err, Address: address, SortOrder: deviceConfig.SortOrder}
		if item.monitor == nil {
			if device.Error == "" {
				device.Error = "设备尚未完成连接设置"
			}
		} else {
			snapshot := item.monitor.Snapshot()
			overview := snapshot.Overview
			device.RouterName = overview.RouterName
			device.Platform = overview.Platform
			device.BoardName = overview.BoardName
			device.Version = overview.Version
			device.CPULoadPercent = overview.CPULoadPercent
			device.MemoryUsedPercent = overview.MemoryUsedPercent
			device.UploadBps = overview.UploadBps
			device.DownloadBps = overview.DownloadBps
			device.TerminalCount = overview.ConnectedDeviceCount
			device.TerminalOnline = overview.TerminalStateCounts.Online
			device.TerminalInactive = overview.TerminalStateCounts.Inactive
			device.TerminalOffline = overview.TerminalStateCounts.Offline
			device.ConnectionCount = overview.ConnectionCount
			device.ConnectionTCP = overview.ConnectionProtocolCounts.TCP
			device.ConnectionUDP = overview.ConnectionProtocolCounts.UDP
			device.ConnectionOther = overview.ConnectionProtocolCounts.Other
			device.Uptime = overview.Uptime
			device.UpdatedAt = overview.UpdatedAt
			fresh := !overview.UpdatedAt.IsZero() && now.Sub(overview.UpdatedAt) <= fleetSnapshotStaleAfter
			if item.started && fresh {
				device.State = "online"
			} else if device.Error == "" {
				device.Error = "采集数据未更新"
			}
			device.Alerting = len(snapshot.Alerts) > 0 || len(snapshot.Warnings) > 0
		}
		if device.State == "offline" {
			result.OfflineDevices++
			device.Alerting = true
		} else {
			result.OnlineDevices++
		}
		if device.Alerting {
			result.AlertDevices++
		}
		result.Devices = append(result.Devices, device)
	}
	result.TotalDevices = len(result.Devices)
	sort.SliceStable(result.Devices, func(i, j int) bool {
		return config.DisplayOrderLess(result.Devices[i].SortOrder, result.Devices[i].Name, result.Devices[j].SortOrder, result.Devices[j].Name)
	})
	sort.SliceStable(result.ManagedOnlyDevices, func(i, j int) bool {
		return config.DisplayOrderLess(result.ManagedOnlyDevices[i].SortOrder, result.ManagedOnlyDevices[i].Name, result.ManagedOnlyDevices[j].SortOrder, result.ManagedOnlyDevices[j].Name)
	})
	return result
}

// AccessTerminals returns the terminal snapshot for deviceID. Monitored devices
// read from their live Monitor snapshot; management-only devices perform a
// cached on-demand RouterOS lookup without starting background polling.
func (m *MonitorManager) AccessTerminals(deviceID string) []accesscontrol.Terminal {
	if m == nil {
		return []accesscontrol.Terminal{}
	}
	m.mu.RLock()
	item := m.items[deviceID]
	if item == nil {
		m.mu.RUnlock()
		return []accesscontrol.Terminal{}
	}
	device := item.device
	mon := item.monitor
	m.mu.RUnlock()
	if device.Enabled && mon != nil {
		snapshot := mon.Snapshot()
		result := make([]accesscontrol.Terminal, 0, len(snapshot.Terminals))
		for _, terminal := range snapshot.Terminals {
			result = append(result, accesscontrol.Terminal{
				ID:          terminal.ID,
				DisplayName: terminal.DisplayName,
				MACAddress:  terminal.MACAddress,
				IPv4:        append([]string(nil), terminal.IPv4...),
				IPv6:        append([]string(nil), terminal.IPv6...),
			})
		}
		return result
	}
	if !device.ManagedEnabled() {
		return []accesscontrol.Terminal{}
	}
	entry := m.loadOnDemand(device)
	result := make([]accesscontrol.Terminal, len(entry.terminals))
	for i, terminal := range entry.terminals {
		result[i] = accesscontrol.Terminal{
			ID:          terminal.ID,
			DisplayName: terminal.DisplayName,
			MACAddress:  terminal.MACAddress,
			IPv4:        append([]string(nil), terminal.IPv4...),
			IPv6:        append([]string(nil), terminal.IPv6...),
		}
	}
	return result
}

// AccessScope returns the local-network scope evidence for deviceID, using the
// live Monitor snapshot when collecting or the cached on-demand topology lookup
// for management-only devices.
func (m *MonitorManager) AccessScope(deviceID string) accesscontrol.Scope {
	if m == nil {
		return accesscontrol.Scope{}
	}
	m.mu.RLock()
	item := m.items[deviceID]
	if item == nil {
		m.mu.RUnlock()
		return accesscontrol.Scope{}
	}
	device := item.device
	mon := item.monitor
	m.mu.RUnlock()
	if device.Enabled && mon != nil {
		return ScopeFromTerminalScope(mon.Snapshot().TerminalScope)
	}
	if !device.ManagedEnabled() {
		return accesscontrol.Scope{}
	}
	entry := m.loadOnDemand(device)
	return accesscontrol.Scope{
		Prefixes:        append([]accesscontrol.ScopePrefix(nil), entry.scope.Prefixes...),
		LocalInterfaces: append([]string(nil), entry.scope.LocalInterfaces...),
	}
}

func (m *MonitorManager) loadOnDemand(device config.DeviceConfig) onDemandSnapshot {
	m.onDemandMu.Lock()
	if m.onDemandCache == nil {
		m.onDemandCache = make(map[string]onDemandSnapshot)
	}
	if m.onDemandInflight == nil {
		m.onDemandInflight = make(map[string]*onDemandCall)
	}
	if m.onDemandGen == nil {
		m.onDemandGen = make(map[string]uint64)
	}
	if cached, ok := m.onDemandCache[device.ID]; ok && time.Since(cached.fetchedAt) < onDemandDiscoveryTTL {
		m.onDemandMu.Unlock()
		return cached
	}
	if inflight, ok := m.onDemandInflight[device.ID]; ok {
		m.onDemandMu.Unlock()
		<-inflight.done
		return inflight.result
	}
	call := &onDemandCall{done: make(chan struct{})}
	m.onDemandInflight[device.ID] = call
	gen := m.onDemandGen[device.ID]
	m.onDemandMu.Unlock()

	client := routeros.NewClient(device.RouterOS.BaseURL, device.RouterOS.Username, device.RouterOS.Password)
	defer client.CloseIdleConnections()
	terminals, scope, err := DiscoverTerminalsAndScope(context.Background(), device.RouterOS, client)
	entry := onDemandSnapshot{
		terminals: terminals,
		scope:     scope,
	}
	if err == nil {
		entry.fetchedAt = time.Now()
	}
	call.result = entry
	call.err = err

	m.onDemandMu.Lock()
	if m.onDemandInflight[device.ID] == call {
		delete(m.onDemandInflight, device.ID)
	}
	if err == nil && m.onDemandGen[device.ID] == gen {
		m.onDemandCache[device.ID] = entry
	}
	m.onDemandMu.Unlock()
	close(call.done)
	return entry
}
