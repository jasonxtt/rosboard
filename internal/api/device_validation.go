package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"rosboard/internal/config"
	"rosboard/internal/iprange"
	"rosboard/internal/routeros"
	"rosboard/internal/service"
)

func writeDeviceValidationError(writer http.ResponseWriter, err error) {
	if errors.Is(err, errVerificationRequired) {
		writeAPIError(writer, http.StatusConflict, "verification_required", err.Error())
		return
	}
	writeAPIError(writer, http.StatusBadRequest, "invalid_device", err.Error())
}

func (s *Server) prepareDevice(ctx context.Context, id string, payload deviceSettingsRequest, existing *config.DeviceConfig) (config.DeviceConfig, bool, error) {
	name := strings.TrimSpace(payload.Name)
	if name == "" {
		return config.DeviceConfig{}, false, errors.New("device name is required")
	}
	username := strings.TrimSpace(payload.Username)
	if username == "" {
		return config.DeviceConfig{}, false, errors.New("username is required")
	}
	password := payload.Password
	if password == "" && existing != nil {
		password = existing.RouterOS.Password
	}
	if password == "" {
		return config.DeviceConfig{}, false, errors.New("password is required")
	}
	baseURL, err := normalizedRouterOSURL(payload.Scheme, payload.Host, payload.Port)
	if err != nil {
		return config.DeviceConfig{}, false, err
	}
	cidrs, err := canonicalCIDRs(payload.TerminalCIDRs)
	if err != nil {
		return config.DeviceConfig{}, false, err
	}
	trafficScope, err := canonicalTrafficScope(payload.TrafficScope)
	if err != nil {
		return config.DeviceConfig{}, false, err
	}
	scope, err := canonicalTerminalScope(payload.TerminalScope)
	if err != nil {
		return config.DeviceConfig{}, false, err
	}
	if err := s.rejectDuplicateEndpoint(id, baseURL); err != nil {
		return config.DeviceConfig{}, false, err
	}

	var monitoringEnabled *bool
	if payload.MonitoringEnabled != nil {
		monitoringEnabled = config.BoolPtr(*payload.MonitoringEnabled)
	} else if existing != nil && existing.MonitoringEnabled != nil {
		monitoringEnabled = config.BoolPtr(*existing.MonitoringEnabled)
	}
	effectiveMonitoring := payload.Enabled
	if monitoringEnabled != nil {
		effectiveMonitoring = payload.Enabled && *monitoringEnabled
	}

	connectionChanged := existing == nil || existing.RouterOS.BaseURL != baseURL || existing.RouterOS.Username != username || existing.RouterOS.Password != password
	allowed := make(map[string]struct{})
	consumeTicket := false
	skipInterfaceValidation := false
	var verifiedTicket verificationTicket
	if strings.TrimSpace(payload.VerificationToken) != "" {
		ticket, err := s.tickets.validate(payload.VerificationToken, connectionFingerprint(baseURL, username, password))
		if err == nil {
			allowed = ticket.interfaces
			verifiedTicket = ticket
			consumeTicket = true
		} else if !errors.Is(err, errVerificationRequired) {
			return config.DeviceConfig{}, false, err
		} else {
			return config.DeviceConfig{}, false, errVerificationRequired
		}
	} else if connectionChanged {
		// Keep the legacy API path usable for callers that do not yet perform a
		// full preview. The frontend always sends a verification ticket.
		verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		interfaces, verifyErr := routeros.NewClient(baseURL, username, password).Interfaces(verifyCtx)
		cancel()
		if verifyErr != nil {
			return config.DeviceConfig{}, false, errors.New("unable to verify RouterOS connection")
		}
		for _, item := range interfaces {
			if name := strings.TrimSpace(item.Name); name != "" {
				allowed[name] = struct{}{}
			}
		}
	} else if !effectiveMonitoring {
		// Turning monitoring off or saving a management-only device without
		// connection changes should not fail if the router is temporarily offline.
		skipInterfaceValidation = true
	} else {
		verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		interfaces, err := routeros.NewClient(baseURL, username, password).Interfaces(verifyCtx)
		if err != nil {
			return config.DeviceConfig{}, false, errors.New("unable to refresh RouterOS interfaces")
		}
		for _, item := range interfaces {
			if value := strings.TrimSpace(item.Name); value != "" {
				allowed[value] = struct{}{}
			}
		}
	}
	if !skipInterfaceValidation {
		if err := validateTrafficScopeInterfaces(trafficScope, allowed); err != nil {
			return config.DeviceConfig{}, false, err
		}
	}
	interfaces := []string{}
	legacyTraffic := len(cleanStrings(payload.TrafficInterfaces)) > 0 && !strings.EqualFold(trafficScope.Mode, "auto")
	if legacyTraffic {
		if skipInterfaceValidation {
			interfaces = cleanStrings(payload.TrafficInterfaces)
		} else {
			interfaces, err = validateSelectedInterfaces(payload.TrafficInterfaces, allowed)
			if err != nil {
				return config.DeviceConfig{}, false, err
			}
			trafficCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := routeros.NewClient(baseURL, username, password).VerifyTrafficInterfaces(trafficCtx, interfaces); err != nil {
				return config.DeviceConfig{}, false, err
			}
		}
	}
	if !legacyTraffic {
		// Automatic results are runtime-only; persist rules, not selected names.
		trafficScope.Mode = "auto"
		if effectiveMonitoring && consumeTicket && len(trafficScope.IncludeInterfaces) == 0 {
			_, preview := service.PreviewScopes(config.RouterOSConfig{TrafficScope: trafficScope, TerminalScope: scope}, verifiedTicket.topology)
			if len(preview.Interfaces) == 0 {
				return config.DeviceConfig{}, false, errors.New("unable to identify an ISP traffic interface; add a traffic-scope include interface")
			}
		}
	}

	var mosDNS config.MosDNSConfig
	if payload.MosDNS != nil {
		mosDNS = config.MosDNSConfig{
			Enabled:             payload.MosDNS.Enabled,
			BaseURL:             config.NormalizeMosDNSBaseURL(payload.MosDNS.BaseURL),
			SyncIntervalMinutes: payload.MosDNS.SyncIntervalMinutes,
			MatchWindowMinutes:  payload.MosDNS.MatchWindowMinutes,
		}
		if mosDNS.SyncIntervalMinutes == 0 {
			mosDNS.SyncIntervalMinutes = 5
		}
		if mosDNS.MatchWindowMinutes == 0 {
			mosDNS.MatchWindowMinutes = 30
		}
		if mosDNS.Enabled && strings.TrimSpace(mosDNS.BaseURL) == "" {
			return config.DeviceConfig{}, false, errors.New("MosDNS 地址不能为空")
		}
		if mosDNS.Configured() && (mosDNS.SyncIntervalMinutes <= 0 || mosDNS.MatchWindowMinutes <= 0) {
			return config.DeviceConfig{}, false, errors.New("MosDNS 同步周期和证据窗口必须为正数")
		}
	} else if existing != nil {
		// Device editors that do not manage recognition settings must not
		// clobber the per-device MosDNS configuration saved elsewhere.
		mosDNS = existing.MosDNS
	}

	device := config.DeviceConfig{
		ID: id, Name: name, Enabled: payload.Enabled, MonitoringEnabled: monitoringEnabled,
		RouterOS: config.RouterOSConfig{
			BaseURL: baseURL, Username: username, Password: password,
			TrafficInterfaces: interfaces, TrafficScope: trafficScope, TerminalCIDRs: cidrs, TerminalScope: scope,
		},
		MosDNS: mosDNS,
	}
	if existing != nil {
		if !connectionChanged {
			device.ContainerSSHHostKey = existing.ContainerSSHHostKey
			device.ContainerSSHPort = existing.ContainerSSHPort
			if existing.ContainerTransfer != nil {
				transfer := *existing.ContainerTransfer
				device.ContainerTransfer = &transfer
			}
		}
		device.Archived = existing.Archived
		device.SortOrder = existing.SortOrder
		// Device editors do not manage recognition settings; preserve them so a
		// connection-only save cannot wipe per-device recognition state.
		device.ProtocolAnalysis = existing.ProtocolAnalysis
		device.FeatureLibrary = existing.FeatureLibrary
		if existing.ManagedAccount != nil {
			managedAccount := *existing.ManagedAccount
			device.ManagedAccount = &managedAccount
		}
	}
	return device, consumeTicket, nil
}

func canonicalCIDRs(values []string) ([]string, error) {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		var canonicals []string
		if iprange.IsRange(value) {
			prefixes, err := iprange.Prefixes(value)
			if err != nil {
				return nil, err
			}
			for _, prefix := range prefixes {
				canonicals = append(canonicals, prefix.String())
			}
		} else {
			_, network, err := net.ParseCIDR(value)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q", value)
			}
			canonicals = []string{network.String()}
		}
		for _, canonical := range canonicals {
			if _, ok := seen[canonical]; ok {
				continue
			}
			seen[canonical] = struct{}{}
			result = append(result, canonical)
		}
	}
	sort.Strings(result)
	return result, nil
}

func canonicalTrafficScope(scope config.TrafficScopeConfig) (config.TrafficScopeConfig, error) {
	scope.Mode = strings.ToLower(strings.TrimSpace(scope.Mode))
	if scope.Mode != "" && scope.Mode != "auto" {
		return config.TrafficScopeConfig{}, errors.New("traffic scope mode must be auto")
	}
	scope.IncludeInterfaces = normalizedStrings(scope.IncludeInterfaces)
	scope.ExcludeInterfaces = normalizedStrings(scope.ExcludeInterfaces)
	for _, name := range scope.IncludeInterfaces {
		for _, excluded := range scope.ExcludeInterfaces {
			if strings.EqualFold(name, excluded) {
				return config.TrafficScopeConfig{}, fmt.Errorf("interface %q is both included and excluded", name)
			}
		}
	}
	return scope, nil
}

func canonicalTerminalScope(scope config.TerminalScopeConfig) (config.TerminalScopeConfig, error) {
	scope.Mode = strings.ToLower(strings.TrimSpace(scope.Mode))
	if scope.Mode != "" && scope.Mode != "auto" {
		return config.TerminalScopeConfig{}, errors.New("terminal scope mode must be auto")
	}
	scope.IncludeInterfaces = normalizedStrings(scope.IncludeInterfaces)
	scope.ExcludeInterfaces = normalizedStrings(scope.ExcludeInterfaces)
	for _, name := range scope.IncludeInterfaces {
		for _, excluded := range scope.ExcludeInterfaces {
			if strings.EqualFold(name, excluded) {
				return config.TerminalScopeConfig{}, fmt.Errorf("interface %q is both included and excluded", name)
			}
		}
	}
	var err error
	if scope.IncludeCIDRs, err = canonicalCIDRs(scope.IncludeCIDRs); err != nil {
		return config.TerminalScopeConfig{}, err
	}
	if scope.ExcludeCIDRs, err = canonicalCIDRs(scope.ExcludeCIDRs); err != nil {
		return config.TerminalScopeConfig{}, err
	}
	return scope, nil
}

func normalizedStrings(values []string) []string {
	seen := map[string]struct{}{}
	result := []string{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value != "" {
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				result = append(result, value)
			}
		}
	}
	sort.Strings(result)
	return result
}

func (s *Server) rejectDuplicateEndpoint(id, baseURL string) error {
	for _, candidate := range s.configSnapshot().Devices {
		if candidate.ID == id || candidate.Archived {
			continue
		}
		scheme, host, port := routerOSConnectionParts(candidate.RouterOS.BaseURL)
		normalized, err := normalizedRouterOSURL(scheme, host, port)
		if err == nil && normalized == baseURL {
			return errors.New("another device already uses this RouterOS endpoint")
		}
	}
	return nil
}
