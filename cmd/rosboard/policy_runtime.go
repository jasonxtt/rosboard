package main

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/config"
	"rosboard/internal/policy"
	"rosboard/internal/policyv2"
	"rosboard/internal/routeros"
	"rosboard/internal/service"
	"rosboard/internal/store"
)

// assemblePolicyRuntimes creates device-scoped appliers using the same
// RouterOS REST credentials as monitoring.
func assemblePolicyRuntimes(cfg config.Config, storage *store.Store, monitorManager *service.MonitorManager, manager *policyv2.Manager, beforeWrite func(context.Context) error) error {
	for _, device := range cfg.Devices {
		if err := syncDevicePolicyRuntime(device, storage, monitorManager, manager, beforeWrite); err != nil {
			return err
		}
	}
	return nil
}

// syncDevicePolicyRuntime registers, updates, or unregisters a single device's
// policy v2 runtime applier in place without restarting the panel.
func syncDevicePolicyRuntime(device config.DeviceConfig, storage *store.Store, monitorManager *service.MonitorManager, manager *policyv2.Manager, beforeWrite func(context.Context) error) error {
	if manager == nil {
		return nil
	}
	if !device.Enabled || device.Archived || strings.TrimSpace(device.RouterOS.Username) == "" || device.RouterOS.Password == "" {
		manager.UnregisterApplier(device.ID)
		return nil
	}
	deviceStore, err := storage.OpenDevice(device.ID)
	if err != nil {
		return err
	}
	repo := deviceStore.PolicyRepository()
	if err := repo.EnsureUnifiedTrafficRulesMigrated(context.Background()); err != nil {
		return err
	}
	reader := routeros.NewClient(device.RouterOS.BaseURL, device.RouterOS.Username, device.RouterOS.Password)
	mutation := routeros.NewMutationClient(device.RouterOS.BaseURL, device.RouterOS.Username, device.RouterOS.Password)
	mutation.SetWriteGate(beforeWrite)
	applier := &policyv2.Applier{
		Mutation:                      mutation,
		Reader:                        reader,
		Repo:                          repo,
		Access:                        deviceStore.AccessRepository(),
		Terminals:                     accessTerminalResolver(monitorManager, device.ID),
		Scope:                         accessScopeResolver(monitorManager, device.ID),
		Refresh:                       policySourceRefresher(policy.NewSourceFetcher(policy.FetcherOptions{}), device.ID),
		SkipBackgroundAccessReconcile: !device.CollectEnabled(),
	}
	return manager.RegisterApplier(device.ID, applier)
}

func accessTerminalResolver(manager *service.MonitorManager, deviceID string) policyv2.TerminalResolver {
	if manager == nil {
		return nil
	}
	return func() []accesscontrol.Terminal {
		return manager.AccessTerminals(deviceID)
	}
}

// accessScopeResolver exposes local-network evidence to the access-control
// desired builder. Monitored devices read from their cached snapshot;
// management-only devices perform an on-demand topology lookup.
func accessScopeResolver(manager *service.MonitorManager, deviceID string) policyv2.ScopeResolver {
	if manager == nil {
		return nil
	}
	return func() accesscontrol.Scope {
		return manager.AccessScope(deviceID)
	}
}

func policySourceRefresher(fetcher *policy.SourceFetcher, deviceID string) policyv2.SourceRefresher {
	return func(ctx context.Context, source policyv2.Source) (policyv2.SourceRefresh, error) {
		preview, err := fetcher.Preview(ctx, source.URL, policy.FetchOptions{ETag: source.ETag, LastModified: source.LastModified, Kind: source.Kind})
		if err != nil {
			return policyv2.SourceRefresh{}, err
		}
		result := policyv2.SourceRefresh{NotModified: preview.NotModified, ETag: preview.ETag, LastModified: preview.LastModified}
		if preview.NotModified {
			return result, nil
		}
		legacyVersion, legacyRules, err := preview.PendingVersion(deviceID, source.ID, uuid.NewString())
		if err != nil {
			return policyv2.SourceRefresh{}, err
		}
		counts := map[string]int{}
		diff := map[string]any{}
		_ = json.Unmarshal(legacyVersion.CountsJSON, &counts)
		_ = json.Unmarshal(legacyVersion.DiffSummaryJSON, &diff)
		version := policyv2.SourceVersion{
			ID: legacyVersion.ID, SourceID: source.ID, SHA256: legacyVersion.SHA256,
			CompressedYAML: append([]byte(nil), legacyVersion.CompressedYAML...), State: "pending",
			HTTPStatus: preview.StatusCode, Counts: counts, Diff: diff, CreatedAt: time.Now().UTC(),
		}
		rules := make([]policyv2.SourceRule, len(legacyRules))
		for index, rule := range legacyRules {
			rules[index] = policyv2.SourceRule{VersionID: version.ID, RuleType: rule.RuleType, Domain: rule.Domain}
		}
		result.Version, result.Rules = &version, rules
		return result, nil
	}
}
