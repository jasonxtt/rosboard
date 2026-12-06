package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	DownloadProxyURL            string             `yaml:"download_proxy_url,omitempty" json:"-"`
	Path                        string             `yaml:"-"`
	ListenAddress               string             `yaml:"listen_address"`
	DataDir                     string             `yaml:"data_dir"`
	PollIntervalSeconds         int                `yaml:"poll_interval_seconds"`
	RealtimePollIntervalSeconds int                `yaml:"realtime_poll_interval_seconds"`
	TerminalPollIntervalSeconds int                `yaml:"terminal_poll_interval_seconds"`
	SampleRetentionHours        int                `yaml:"sample_retention_hours"`
	AllowedCIDRs                []string           `yaml:"allowed_cidrs"`
	TrustedProxyCIDRs           TrustedProxyConfig `yaml:"trusted_proxy_cidrs,omitempty"`
	RouterOS                    RouterOSConfig     `yaml:"routeros,omitempty"`
	Devices                     []DeviceConfig     `yaml:"devices,omitempty"`

	// ProtocolAnalysis is runtime-only (see ProtocolAnalysisConfig).
	ProtocolAnalysis ProtocolAnalysisConfig `yaml:"-"`
}

// TrustedProxyConfig controls whether rosboard uses the external origin
// reported by a reverse proxy. The YAML value accepts either true/false or a
// CIDR sequence. true is a convenience mode for deployments where the proxy
// source address is difficult to keep stable (for example, a Docker
// container); a CIDR sequence keeps the stricter source-address allowlist.
type TrustedProxyConfig struct {
	TrustAll bool
	CIDRs    []string
}

func (c *TrustedProxyConfig) UnmarshalYAML(node *yaml.Node) error {
	*c = TrustedProxyConfig{}
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag != "!!bool" {
			return errors.New("trusted_proxy_cidrs must be a boolean or a CIDR list")
		}
		var enabled bool
		if err := node.Decode(&enabled); err != nil {
			return fmt.Errorf("trusted_proxy_cidrs must be a boolean or a CIDR list: %w", err)
		}
		c.TrustAll = enabled
		return nil
	case yaml.SequenceNode:
		if err := node.Decode(&c.CIDRs); err != nil {
			return fmt.Errorf("trusted_proxy_cidrs must be a boolean or a CIDR list: %w", err)
		}
		return nil
	default:
		return errors.New("trusted_proxy_cidrs must be a boolean or a CIDR list")
	}
}

func (c TrustedProxyConfig) MarshalYAML() (any, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	if c.TrustAll {
		return true, nil
	}
	return c.CIDRs, nil
}

func (c TrustedProxyConfig) IsZero() bool {
	return !c.TrustAll && len(c.CIDRs) == 0
}

func (c TrustedProxyConfig) Clone() TrustedProxyConfig {
	return TrustedProxyConfig{TrustAll: c.TrustAll, CIDRs: append([]string(nil), c.CIDRs...)}
}

type MosDNSConfig struct {
	Enabled             bool   `yaml:"enabled" json:"enabled"`
	BaseURL             string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	SyncIntervalMinutes int    `yaml:"sync_interval_minutes,omitempty" json:"sync_interval_minutes,omitempty"`
	MatchWindowMinutes  int    `yaml:"match_window_minutes,omitempty" json:"match_window_minutes,omitempty"`
}

// ProtocolAnalysisConfig is a runtime-only carrier: recognition settings live
// per device in DeviceConfig, and the manager copies the owning device's flag
// here when building that device's monitor configuration. It is never
// persisted as a global section.
type ProtocolAnalysisConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
}

// FeatureLibraryConfig is retained only so legacy per-device YAML can be
// decoded and preserved while its match window migrates to MosDNS.
type FeatureLibraryConfig struct {
	Enabled              bool   `yaml:"enabled" json:"enabled"`
	SourceURL            string `yaml:"source_url,omitempty" json:"source_url,omitempty"`
	RefreshIntervalHours int    `yaml:"refresh_interval_hours,omitempty" json:"refresh_interval_hours,omitempty"`
	MatchWindowMinutes   int    `yaml:"match_window_minutes,omitempty" json:"match_window_minutes,omitempty"`
}

const DefaultDeviceID = "default"

// ContainerTransferConfig is private device configuration. An override never
// borrows a missing password; first-use SSH identity is verified automatically.
type ContainerTransferConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password" json:"-"`
	HostKey  string `yaml:"host_key"`
	Port     int    `yaml:"port,omitempty"`
}

func (d DeviceConfig) ContainerTransferCredentials() ContainerTransferConfig {
	if d.ContainerTransfer != nil {
		c := *d.ContainerTransfer
		if c.Port == 0 {
			c.Port = 22
		}
		return c
	}
	port := d.ContainerSSHPort
	if port == 0 {
		port = 22
	}
	return ContainerTransferConfig{Username: d.RouterOS.Username, Password: d.RouterOS.Password, HostKey: d.ContainerSSHHostKey, Port: port}
}

type DeviceConfig struct {
	// Transfer identity stays private and is invalidated on connection changes.
	ContainerTransfer   *ContainerTransferConfig `yaml:"container_transfer,omitempty" json:"-"`
	ContainerSSHPort    int                      `yaml:"container_ssh_port,omitempty"`
	ContainerSSHHostKey string                   `yaml:"container_ssh_host_key,omitempty"`
	ID                  string                   `yaml:"id"`
	Name                string                   `yaml:"name"`
	Enabled             bool                     `yaml:"enabled"`
	// MonitoringEnabled controls background monitoring/collection independently
	// of device management. When nil (legacy configs), it defaults to Enabled.
	MonitoringEnabled *bool                   `yaml:"monitoring_enabled,omitempty"`
	Archived          bool                    `yaml:"archived,omitempty"`
	SortOrder         int                     `yaml:"sort_order,omitempty"`
	ManagedAccount    *ManagedRouterOSAccount `yaml:"managed_account,omitempty"`
	RouterOS          RouterOSConfig          `yaml:"routeros"`
	ProtocolAnalysis  bool                    `yaml:"protocol_analysis"`
	FeatureLibrary    FeatureLibraryConfig    `yaml:"feature_library,omitempty"`
	MosDNS            MosDNSConfig            `yaml:"mosdns,omitempty"`
}

func BoolPtr(value bool) *bool { return &value }

// MonitoringFlag returns the persisted monitoring/collection preference,
// defaulting to Enabled for legacy configs that predate MonitoringEnabled.
func (d DeviceConfig) MonitoringFlag() bool {
	if !d.Enabled {
		return false
	}
	if d.MonitoringEnabled == nil {
		return true
	}
	return *d.MonitoringEnabled
}

// ManagedEnabled reports whether this device is active for on-demand host
// management (containers, policy routing, access control, target library, etc.).
func (d DeviceConfig) ManagedEnabled() bool {
	return d.Enabled && !d.Archived && d.RouterOS.Configured()
}

// CollectEnabled reports whether this device runs background real-time
// monitoring/collection and MosDNS synchronization.
func (d DeviceConfig) CollectEnabled() bool {
	return d.ManagedEnabled() && d.MonitoringFlag()
}

type ManagedRouterOSAccount struct {
	Username  string `yaml:"username"`
	GroupName string `yaml:"group_name"`
}

type RouterOSConfig struct {
	BaseURL  string `yaml:"base_url"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// TrafficInterfaces is the legacy manual traffic-selection setting.
	TrafficInterfaces []string            `yaml:"traffic_interfaces,omitempty"`
	TrafficScope      TrafficScopeConfig  `yaml:"traffic_scope,omitempty"`
	TerminalCIDRs     []string            `yaml:"terminal_cidrs,omitempty"`
	TerminalScope     TerminalScopeConfig `yaml:"terminal_scope,omitempty"`
}

type TrafficScopeConfig struct {
	Mode              string   `yaml:"mode,omitempty" json:"mode,omitempty"`
	IncludeInterfaces []string `yaml:"include_interfaces,omitempty" json:"include_interfaces,omitempty"`
	ExcludeInterfaces []string `yaml:"exclude_interfaces,omitempty" json:"exclude_interfaces,omitempty"`
}

type TerminalScopeConfig struct {
	Mode              string   `yaml:"mode,omitempty" json:"mode,omitempty"`
	IncludeInterfaces []string `yaml:"include_interfaces,omitempty" json:"include_interfaces,omitempty"`
	ExcludeInterfaces []string `yaml:"exclude_interfaces,omitempty" json:"exclude_interfaces,omitempty"`
	IncludeCIDRs      []string `yaml:"include_cidrs,omitempty" json:"include_cidrs,omitempty"`
	ExcludeCIDRs      []string `yaml:"exclude_cidrs,omitempty" json:"exclude_cidrs,omitempty"`
}

func Load(path string) (Config, error) {
	if strings.TrimSpace(path) == "" {
		path = "config.yaml"
	}
	cfg := Config{
		ListenAddress:               ":8080",
		DataDir:                     "./data",
		PollIntervalSeconds:         10,
		RealtimePollIntervalSeconds: 1,
		TerminalPollIntervalSeconds: 5,
		SampleRetentionHours:        48,
		RouterOS: RouterOSConfig{
			BaseURL: "http://10.0.0.1",
		},
	}

	if path != "" {
		payload, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return Config{}, fmt.Errorf("read config: %w", err)
			}
		} else {
			if err := yaml.Unmarshal(payload, &cfg); err != nil {
				return Config{}, fmt.Errorf("parse config: %w", err)
			}
		}
	}

	if err := overrideFromEnv(&cfg); err != nil {
		return Config{}, err
	}
	cfg.normalizeDevices()

	if err := cfg.validate(); err != nil {
		return Config{}, err
	}

	cfg.Path = path
	return finalize(cfg)
}

func finalize(cfg Config) (Config, error) {
	absDataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return Config{}, fmt.Errorf("resolve data dir: %w", err)
	}
	cfg.DataDir = absDataDir

	return cfg, nil
}

func Save(path string, cfg Config) error {
	cfg.Path = ""
	if len(cfg.Devices) > 0 {
		cfg.RouterOS = RouterOSConfig{}
	}
	payload, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, ".rosboard-config-*")
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	temporaryPath := temporary.Name()
	removeTemporary := true
	defer func() {
		_ = temporary.Close()
		if removeTemporary {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		return fmt.Errorf("set temporary config permissions: %w", err)
	}
	if _, err := temporary.Write(payload); err != nil {
		return fmt.Errorf("write temporary config: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("sync temporary config: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary config: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	removeTemporary = false
	return nil
}

func overrideFromEnv(cfg *Config) error {
	target := &cfg.RouterOS
	if len(cfg.Devices) > 0 {
		target = &cfg.Devices[0].RouterOS
	}
	if value := strings.TrimSpace(os.Getenv("ROSBOARD_PORT")); value != "" {
		port, err := strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("ROSBOARD_PORT must be a port number between 1 and 65535, got %q", value)
		}
		cfg.ListenAddress = fmt.Sprintf(":%d", port)
	}
	if value := strings.TrimSpace(os.Getenv("ROSBOARD_LISTEN_ADDRESS")); value != "" {
		cfg.ListenAddress = value
	}
	if value := strings.TrimSpace(os.Getenv("ROSBOARD_DATA_DIR")); value != "" {
		cfg.DataDir = value
	}
	if value := strings.TrimSpace(os.Getenv("ROSBOARD_ROUTEROS_BASE_URL")); value != "" {
		target.BaseURL = value
		cfg.RouterOS.BaseURL = value
	}
	if value := strings.TrimSpace(os.Getenv("ROSBOARD_ROUTEROS_USERNAME")); value != "" {
		target.Username = value
		cfg.RouterOS.Username = value
	}
	if value := os.Getenv("ROSBOARD_ROUTEROS_PASSWORD"); value != "" {
		target.Password = value
		cfg.RouterOS.Password = value
	}
	return nil
}

func (c Config) validate() error {
	if c.PollIntervalSeconds <= 0 {
		return errors.New("poll_interval_seconds must be positive")
	}
	if c.RealtimePollIntervalSeconds <= 0 {
		return errors.New("realtime_poll_interval_seconds must be positive")
	}
	if c.TerminalPollIntervalSeconds <= 0 {
		return errors.New("terminal_poll_interval_seconds must be positive")
	}
	if c.SampleRetentionHours <= 0 {
		return errors.New("sample_retention_hours must be positive")
	}
	if err := c.TrustedProxyCIDRs.validate(); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(c.Devices))
	for index, device := range c.Devices {
		if strings.TrimSpace(device.ID) == "" {
			return fmt.Errorf("devices[%d].id is required", index)
		}
		if _, exists := seen[device.ID]; exists {
			return fmt.Errorf("devices[%d].id %q is duplicated", index, device.ID)
		}
		seen[device.ID] = struct{}{}
		if strings.TrimSpace(device.Name) == "" {
			return fmt.Errorf("devices[%d].name is required", index)
		}
		if err := device.RouterOS.TerminalScope.validate(); err != nil {
			return fmt.Errorf("devices[%d].routeros.terminal_scope: %w", index, err)
		}
		if err := device.RouterOS.TrafficScope.validate(); err != nil {
			return fmt.Errorf("devices[%d].routeros.traffic_scope: %w", index, err)
		}
		if device.MosDNS.Enabled && strings.TrimSpace(device.MosDNS.BaseURL) == "" {
			return fmt.Errorf("devices[%d].mosdns.base_url is required when enabled", index)
		}
		if device.MosDNS.Configured() && device.MosDNS.SyncIntervalMinutes <= 0 {
			return fmt.Errorf("devices[%d].mosdns.sync_interval_minutes must be positive", index)
		}
		if device.MosDNS.Configured() && device.MosDNS.MatchWindowMinutes <= 0 {
			return fmt.Errorf("devices[%d].mosdns.match_window_minutes must be positive", index)
		}
	}
	if len(c.Devices) == 0 {
		if err := c.RouterOS.TerminalScope.validate(); err != nil {
			return fmt.Errorf("routeros.terminal_scope: %w", err)
		}
		if err := c.RouterOS.TrafficScope.validate(); err != nil {
			return fmt.Errorf("routeros.traffic_scope: %w", err)
		}
	}
	return nil
}

func validateCIDRs(field string, values []string) error {
	for index, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return fmt.Errorf("%s[%d] must not be empty", field, index)
		}
		if _, _, err := net.ParseCIDR(trimmed); err != nil {
			return fmt.Errorf("%s[%d] %q is invalid: %w", field, index, trimmed, err)
		}
	}
	return nil
}

func (c TrustedProxyConfig) validate() error {
	if c.TrustAll && len(c.CIDRs) > 0 {
		return errors.New("trusted_proxy_cidrs cannot combine true with a CIDR list")
	}
	return validateCIDRs("trusted_proxy_cidrs", c.CIDRs)
}

// NormalizeMosDNSBaseURL keeps the config/client contract URL-shaped while
// allowing the settings UI to accept a plain address such as 10.0.0.3.
func NormalizeMosDNSBaseURL(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.Contains(value, "://") {
		return value
	}
	return "http://" + value
}

func (c MosDNSConfig) Configured() bool {
	return c.Enabled && strings.TrimSpace(c.BaseURL) != ""
}

func (scope TrafficScopeConfig) validate() error {
	included := make(map[string]struct{}, len(scope.IncludeInterfaces))
	for _, name := range scope.IncludeInterfaces {
		name = strings.TrimSpace(name)
		if name != "" {
			included[strings.ToLower(name)] = struct{}{}
		}
	}
	for _, name := range scope.ExcludeInterfaces {
		name = strings.TrimSpace(name)
		if name != "" {
			if _, exists := included[strings.ToLower(name)]; exists {
				return fmt.Errorf("interface %q is both included and excluded", name)
			}
		}
	}
	if mode := strings.TrimSpace(scope.Mode); mode != "" && !strings.EqualFold(mode, "auto") {
		return fmt.Errorf("mode must be auto")
	}
	return nil
}

func (scope TerminalScopeConfig) validate() error {
	included := make(map[string]struct{}, len(scope.IncludeInterfaces))
	for _, name := range scope.IncludeInterfaces {
		name = strings.TrimSpace(name)
		if name != "" {
			included[strings.ToLower(name)] = struct{}{}
		}
	}
	for _, name := range scope.ExcludeInterfaces {
		name = strings.TrimSpace(name)
		if name != "" {
			if _, exists := included[strings.ToLower(name)]; exists {
				return fmt.Errorf("interface %q is both included and excluded", name)
			}
		}
	}
	if mode := strings.TrimSpace(scope.Mode); mode != "" && !strings.EqualFold(mode, "auto") {
		return fmt.Errorf("mode must be auto")
	}
	return nil
}

func (c Config) RouterOSConfigured() bool {
	if len(c.Devices) == 0 {
		return c.RouterOS.Configured()
	}
	return len(c.ActiveDevices()) > 0
}

func (c Config) ActiveDevices() []DeviceConfig {
	devices := make([]DeviceConfig, 0, len(c.Devices))
	for _, device := range c.Devices {
		if device.Enabled && !device.Archived && device.RouterOS.Configured() {
			devices = append(devices, device)
		}
	}
	return devices
}

func (c Config) Device(id string) (DeviceConfig, bool) {
	for _, device := range c.Devices {
		if device.ID == id {
			return device, true
		}
	}
	return DeviceConfig{}, false
}

func (c *Config) normalizeDevices() {
	if len(c.Devices) == 0 {
		if c.RouterOS.Configured() {
			c.Devices = []DeviceConfig{{
				ID:        DefaultDeviceID,
				Name:      "RouterOS",
				Enabled:   true,
				SortOrder: 1,
				RouterOS:  c.RouterOS,
				MosDNS:    MosDNSConfig{SyncIntervalMinutes: 5, MatchWindowMinutes: 30},
			}}
		}
		return
	}
	for index := range c.Devices {
		c.Devices[index].ID = strings.TrimSpace(c.Devices[index].ID)
		c.Devices[index].Name = strings.TrimSpace(c.Devices[index].Name)
		c.Devices[index].MosDNS.BaseURL = NormalizeMosDNSBaseURL(c.Devices[index].MosDNS.BaseURL)
		if c.Devices[index].MosDNS.SyncIntervalMinutes == 0 {
			c.Devices[index].MosDNS.SyncIntervalMinutes = 5
		}
		if c.Devices[index].MosDNS.MatchWindowMinutes == 0 {
			c.Devices[index].MosDNS.MatchWindowMinutes = c.Devices[index].FeatureLibrary.MatchWindowMinutes
			if c.Devices[index].MosDNS.MatchWindowMinutes <= 0 {
				c.Devices[index].MosDNS.MatchWindowMinutes = 30
			}
		}
		if c.Devices[index].SortOrder < 0 {
			c.Devices[index].SortOrder = 0
		}
	}
	if !deviceSortOrderConfigured(c.Devices) {
		// Legacy config without sort_order: assign positions matching the
		// previous name-sorted display order so upgrades keep the same order.
		sorted := append([]DeviceConfig(nil), c.Devices...)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
		for index := range sorted {
			sorted[index].SortOrder = index + 1
		}
		c.Devices = sorted
	}
	// The config slice is the single source of truth for display order: keep
	// it identical to the effective sort order everywhere.
	SortDevicesByDisplayOrder(c.Devices)
	for _, device := range c.Devices {
		if device.Enabled && !device.Archived {
			c.RouterOS = device.RouterOS
			return
		}
	}
	c.RouterOS = c.Devices[0].RouterOS
}

func deviceSortOrderConfigured(devices []DeviceConfig) bool {
	for _, device := range devices {
		if device.SortOrder > 0 {
			return true
		}
	}
	return false
}

// DisplayOrderLess orders devices by (sortOrder, name): positive sort_order
// values ascending with ties broken by name, and non-positive (unconfigured)
// values always last, name-sorted among themselves.
func DisplayOrderLess(aOrder int, aName string, bOrder int, bName string) bool {
	aConfigured, bConfigured := aOrder > 0, bOrder > 0
	if !aConfigured || !bConfigured {
		if !aConfigured && !bConfigured {
			return aName < bName
		}
		return bOrder <= 0
	}
	if aOrder != bOrder {
		return aOrder < bOrder
	}
	return aName < bName
}

// SortDevicesByDisplayOrder sorts device configs into display order in place.
func SortDevicesByDisplayOrder(devices []DeviceConfig) {
	sort.SliceStable(devices, func(i, j int) bool {
		return DisplayOrderLess(devices[i].SortOrder, devices[i].Name, devices[j].SortOrder, devices[j].Name)
	})
}

// NextDeviceSortOrder returns the sort position for a device appended to the
// end of the current display order: one past the largest configured value,
// or 1 when no device carries a configured order yet.
func NextDeviceSortOrder(devices []DeviceConfig) int {
	next := 1
	for _, device := range devices {
		if device.SortOrder >= next {
			next = device.SortOrder + 1
		}
	}
	return next
}

func (c RouterOSConfig) Configured() bool {
	return configuredValue(c.BaseURL) && configuredValue(c.Username) && configuredValue(c.Password)
}

func configuredValue(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && value != "replace-me"
}
