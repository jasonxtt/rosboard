package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/policyv2"
	"rosboard/internal/routeros"
	"rosboard/internal/subject"
)

type unifiedPolicyRouter struct {
	policyV2Router
}

func (unifiedPolicyRouter) PolicyList(_ context.Context, menu routeros.ReadMenu, _ []string) ([]routeros.RouterOSObject, error) {
	switch menu {
	case routeros.ReadMenuIPDNS:
		return []routeros.RouterOSObject{{"servers": "192.0.2.53"}}, nil
	case routeros.ReadMenuInterfaceList:
		return []routeros.RouterOSObject{{"name": "LAN"}}, nil
	case routeros.ReadMenuInterface:
		return []routeros.RouterOSObject{
			{"name": "bridge-lan", "type": "bridge", "running": "true"},
			{"name": "pppoe-out1", "type": "pppoe-out", "running": "true"},
		}, nil
	case routeros.ReadMenuFirewallTracking:
		return []routeros.RouterOSObject{{"enabled": "auto"}}, nil
	case routeros.ReadMenuIPRoute:
		return []routeros.RouterOSObject{{"dst-address": "0.0.0.0/0", "gateway": "pppoe-out1", "immediate-gw": "pppoe-out1", "active": "true", "routing-table": "main"}}, nil
	default:
		return []routeros.RouterOSObject{}, nil
	}
}

func newUnifiedPolicyAPIServer(t *testing.T) (*Server, func()) {
	t.Helper()
	server, storage := newPolicyV2APIServer(t)
	deviceStore, err := storage.OpenDevice("edge")
	if err != nil {
		storage.Close()
		t.Fatal(err)
	}
	router := unifiedPolicyRouter{}
	scope := func() accesscontrol.Scope {
		return accesscontrol.Scope{
			Prefixes:        []accesscontrol.ScopePrefix{{CIDR: "10.0.0.0/24", Family: "ipv4", Interface: "bridge-lan"}},
			LocalInterfaces: []string{"bridge-lan"},
		}
	}
	if err := server.policy.RegisterApplier("edge", &policyv2.Applier{
		Reader:   router,
		Mutation: router,
		Repo:     deviceStore.PolicyRepository(),
		Access:   deviceStore.AccessRepository(),
		Scope:    scope,
	}); err != nil {
		storage.Close()
		t.Fatal(err)
	}
	return server, func() { _ = storage.Close() }
}

func TestUnifiedTrafficRulesOverviewMigratesLegacyAccessAndEnrichesRules(t *testing.T) {
	server, cleanup := newUnifiedPolicyAPIServer(t)
	defer cleanup()
	ctx := context.Background()
	deviceStore, err := server.store.OpenDevice("edge")
	if err != nil {
		t.Fatal(err)
	}
	repo := deviceStore.PolicyRepository()
	accessRepo := deviceStore.AccessRepository()

	if _, err := repo.SaveEgress(ctx, policyv2.Egress{
		ID: "eg-wan1", Name: "WAN1", Enabled: true,
		Families: []policyv2.EgressFamily{{Family: policyv2.FamilyIPv4, Enabled: true, Gateway: "198.51.100.1"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveSource(ctx, policyv2.Source{ID: "tl-social", Type: "manual", Kind: policyv2.KindIP, Name: "Social", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveRoutingRule(ctx, policyv2.RoutingRule{
		ID:            "rr-social-wan",
		Name:          "Social 走 WAN1",
		Action:        policyv2.RuleActionEgress,
		EgressID:      "eg-wan1",
		TargetScope:   policyv2.RuleTargetScopeTargets,
		TargetListIDs: []string{"tl-social"},
		SourceScope:   &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceIP},
		Subject:       policyv2.Subject{Mode: policyv2.SubjectModeSelected, Prefixes: []string{"10.0.0.10"}},
		Priority:      10,
		Enabled:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := accessRepo.SaveRule(ctx, accesscontrol.AccessRule{
		ID:            "ac-block-social",
		Name:          "禁 Social",
		Subject:       subject.Subject{Mode: subject.ModeAll},
		TargetScope:   accesscontrol.TargetScopeTargets,
		TargetListIDs: []string{"tl-social"},
		Schedule:      accesscontrol.AlwaysSchedule(),
		Enabled:       true,
	}, nil, "admin"); err != nil {
		t.Fatal(err)
	}

	res := policyV2Request(t, server, http.MethodGet, "/overview", "")
	if res.Code != http.StatusOK {
		t.Fatalf("overview status=%d body=%s", res.Code, res.Body.String())
	}
	var payload struct {
		Boundary  string                       `json:"boundary"`
		Terminals []accessTerminalResponse     `json:"terminals"`
		Rules     []unifiedTrafficRuleResponse `json:"rules"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode overview: %v body=%s", err, res.Body.String())
	}
	if payload.Boundary == "" {
		t.Fatalf("expected non-empty unified boundary note")
	}
	if len(payload.Rules) != 2 {
		t.Fatalf("expected 2 unified rules after migration, got %+v", payload.Rules)
	}
	if payload.Rules[0].ID != "access-migrated:ac-block-social" || payload.Rules[0].Action != policyv2.RuleActionBlock {
		t.Fatalf("expected migrated block rule first, got %+v", payload.Rules[0])
	}
	if payload.Rules[1].ID != "rr-social-wan" || payload.Rules[1].Action != policyv2.RuleActionEgress {
		t.Fatalf("expected existing egress rule second, got %+v", payload.Rules[1])
	}
	if payload.Rules[0].Status == "" || payload.Rules[1].Status == "" {
		t.Fatalf("expected enriched status on unified rules: %+v", payload.Rules)
	}
}

func TestUnifiedTrafficRulesProposalDirectBlockAndReorder(t *testing.T) {
	server, cleanup := newUnifiedPolicyAPIServer(t)
	defer cleanup()
	ctx := context.Background()
	deviceStore, err := server.store.OpenDevice("edge")
	if err != nil {
		t.Fatal(err)
	}
	repo := deviceStore.PolicyRepository()
	if _, err := repo.SaveSource(ctx, policyv2.Source{ID: "tl-games", Type: "manual", Kind: policyv2.KindIP, Name: "Games", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SavePendingSourceVersion(ctx, policyv2.SourceVersion{
		ID: "tl-games-v1", SourceID: "tl-games", SHA256: "games1", CompressedYAML: []byte("games"), State: "pending",
	}, []policyv2.SourceRule{{RuleType: "IP-CIDR", Domain: "203.0.113.0/24"}}); err != nil {
		t.Fatal(err)
	}

	// 1. Plan proposal for a direct + internet + all-local (with excludePrefixes) rule without egress payload.
	directRes := policyV2Request(t, server, http.MethodPost, "/plans", `{
		"kind": "routing-policy",
		"proposal": {
			"routingRule": {
				"id": "rr-direct-all",
				"name": "全网直连（排除儿童平板）",
				"action": "direct",
				"targetScope": "internet",
				"sourceScope": {"kind": "all", "excludePrefixes": ["10.0.0.50"]},
				"subject": {"mode": "all", "members": [], "prefixes": []},
				"schedule": {"mode": "always"},
				"priority": 10,
				"enabled": true
			}
		}
	}`)
	if directRes.Code != http.StatusCreated {
		t.Fatalf("direct proposal plan failed: status=%d body=%s", directRes.Code, directRes.Body.String())
	}
	var directPlan policyv2.PlanEnvelope
	if err := json.Unmarshal(directRes.Body.Bytes(), &directPlan); err != nil {
		t.Fatal(err)
	}
	if len(directPlan.Plan.Blockers) != 0 {
		t.Fatalf("direct internet proposal plan had blockers: %+v", directPlan.Plan.Blockers)
	}

	// 2. Plan proposal for a scheduled block rule without egress payload.
	blockRes := policyV2Request(t, server, http.MethodPost, "/plans", `{
		"kind": "routing-policy",
		"proposal": {
			"routingRule": {
				"id": "rr-block-games",
				"name": "夜间禁止游戏",
				"action": "block",
				"targetScope": "targets",
				"targetListIds": ["tl-games"],
				"sourceScope": {"kind": "ip"},
				"subject": {"mode": "selected", "members": [], "prefixes": ["10.0.0.50"]},
				"schedule": {"mode": "weekly", "windows": [{"days": ["mon", "tue"], "start": "21:00", "end": "23:00"}]},
				"priority": 20,
				"enabled": true
			}
		}
	}`)
	if blockRes.Code != http.StatusCreated {
		t.Fatalf("scheduled block proposal plan failed: status=%d body=%s", blockRes.Code, blockRes.Body.String())
	}
	var blockPlan policyv2.PlanEnvelope
	if err := json.Unmarshal(blockRes.Body.Bytes(), &blockPlan); err != nil {
		t.Fatal(err)
	}
	if len(blockPlan.Plan.Blockers) != 0 {
		t.Fatalf("scheduled block proposal plan had blockers: %+v", blockPlan.Plan.Blockers)
	}

	// 3. Persist two rules (deferApply=true) and test direct /rules/reorder + proposal ruleOrder.
	for _, body := range []string{
		`{"id":"r-a","name":"规则 A","action":"block","targetScope":"targets","targetListIds":["tl-games"],"sourceScope":{"kind":"ip"},"subject":{"mode":"selected","prefixes":["10.0.0.51"]},"schedule":{"mode":"always"},"priority":10,"enabled":true,"deferApply":true}`,
		`{"id":"r-b","name":"规则 B","action":"direct","targetScope":"targets","targetListIds":["tl-games"],"sourceScope":{"kind":"ip"},"subject":{"mode":"selected","prefixes":["10.0.0.52"]},"schedule":{"mode":"always"},"priority":20,"enabled":true,"deferApply":true}`,
	} {
		r := policyV2Request(t, server, http.MethodPost, "/rules", body)
		if r.Code != http.StatusOK {
			t.Fatalf("deferApply save failed: status=%d body=%s", r.Code, r.Body.String())
		}
	}

	reorderPlanRes := policyV2Request(t, server, http.MethodPost, "/plans", `{
		"kind": "routing-policy",
		"proposal": {"ruleOrder": ["r-b", "r-a"]}
	}`)
	if reorderPlanRes.Code != http.StatusCreated {
		t.Fatalf("reorder proposal plan failed: status=%d body=%s", reorderPlanRes.Code, reorderPlanRes.Body.String())
	}

	reorderRes := policyV2Request(t, server, http.MethodPost, "/rules/reorder", `{"ruleOrder":["r-b","r-a"],"deferApply":true}`)
	if reorderRes.Code != http.StatusOK {
		t.Fatalf("direct reorder failed: status=%d body=%s", reorderRes.Code, reorderRes.Body.String())
	}
	rules, err := repo.ListRoutingRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 || rules[0].ID != "r-b" || rules[0].Priority != 10 || rules[1].ID != "r-a" || rules[1].Priority != 20 {
		t.Fatalf("unexpected reordered rules: %+v", rules)
	}
}

func TestUnifiedTrafficRulesPreservesOfflineAutoMemberOnEdit(t *testing.T) {
	server, cleanup := newUnifiedPolicyAPIServer(t)
	defer cleanup()
	ctx := context.Background()
	deviceStore, err := server.store.OpenDevice("edge")
	if err != nil {
		t.Fatal(err)
	}
	repo := deviceStore.PolicyRepository()
	if err := repo.EnsureUnifiedTrafficRulesMigrated(ctx); err != nil {
		t.Fatal(err)
	}
	saved, err := repo.SaveRoutingRule(ctx, policyv2.RoutingRule{
		ID:          "rr-offline-ipad",
		Name:        "离线儿童平板断网",
		Action:      policyv2.RuleActionBlock,
		TargetScope: policyv2.RuleTargetScopeInternet,
		SourceScope: &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceDevice},
		Subject: policyv2.Subject{
			Mode: policyv2.SubjectModeSelected,
			Members: []subject.Member{{
				TerminalID: "mac:aa:bb:cc:dd:ee:01",
				Binding:    subject.BindingAuto,
				AnchorMAC:  "AA:BB:CC:DD:EE:01",
				LastIPv4:   []string{"10.0.0.50"},
			}},
		},
		Schedule: accesscontrol.AlwaysSchedule(),
		Priority: 10,
		Enabled:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Edit the schedule while the terminal is NOT in the monitor snapshot.
	planRes := policyV2Request(t, server, http.MethodPost, "/plans", `{
		"kind": "routing-policy",
		"proposal": {
			"routingRule": {
				"id": "`+saved.ID+`",
				"name": "离线儿童平板夜间断网",
				"action": "block",
				"targetScope": "internet",
				"sourceScope": {"kind": "device"},
				"subject": {
					"mode": "selected",
					"members": [{"terminalId": "mac:aa:bb:cc:dd:ee:01", "binding": "auto"}]
				},
				"schedule": {"mode": "weekly", "windows": [{"days": ["mon"], "start": "21:00", "end": "23:00"}]},
				"priority": 10,
				"revision": 1,
				"enabled": true
			}
		}
	}`)
	if planRes.Code != http.StatusCreated {
		t.Fatalf("editing offline auto-follow member should succeed, got status=%d body=%s", planRes.Code, planRes.Body.String())
	}
	var env policyv2.PlanEnvelope
	if err := json.Unmarshal(planRes.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Plan.Blockers) != 0 {
		t.Fatalf("expected zero blockers when editing offline auto member with last IP, got %+v", env.Plan.Blockers)
	}
}

func TestUnifiedTrafficRulesDiscoverySnapshotAndCustomInternetInterfaces(t *testing.T) {
	server, cleanup := newUnifiedPolicyAPIServer(t)
	defer cleanup()

	// 1. discovery-snapshot must include internetEgresses (auto-detected egresses + candidates).
	snapRes := policyV2Request(t, server, http.MethodGet, "/discovery-snapshot", "")
	if snapRes.Code != http.StatusOK {
		t.Fatalf("discovery-snapshot status=%d body=%s", snapRes.Code, snapRes.Body.String())
	}
	var snap struct {
		InternetEgresses *policyv2.InternetEgressDiscovery `json:"internetEgresses"`
	}
	if err := json.Unmarshal(snapRes.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.InternetEgresses == nil || len(snap.InternetEgresses.Egresses["ipv4"]) != 1 || snap.InternetEgresses.Egresses["ipv4"][0] != "pppoe-out1" {
		t.Fatalf("expected auto-discovered pppoe-out1 in discovery-snapshot.internetEgresses, got %+v", snap.InternetEgresses)
	}

	// 2. Plan & save a block+internet rule restricted to custom internetInterfaces=["pppoe-out1"].
	planRes := policyV2Request(t, server, http.MethodPost, "/plans", `{
		"kind": "routing-policy",
		"proposal": {
			"routingRule": {
				"id": "rr-block-pppoe",
				"name": "仅禁 PPPoE 保留 WG",
				"action": "block",
				"targetScope": "internet",
				"internetInterfaces": ["pppoe-out1"],
				"sourceScope": {"kind": "ip"},
				"subject": {"mode": "selected", "prefixes": ["10.0.0.50"]},
				"schedule": {"mode": "always"},
				"priority": 10,
				"enabled": true
			}
		}
	}`)
	if planRes.Code != http.StatusCreated {
		t.Fatalf("custom internetInterfaces plan failed: status=%d body=%s", planRes.Code, planRes.Body.String())
	}
	var env policyv2.PlanEnvelope
	if err := json.Unmarshal(planRes.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Plan.Blockers) != 0 {
		t.Fatalf("expected zero blockers for valid custom internetInterfaces, got %+v", env.Plan.Blockers)
	}

	// 3. Save with deferApply=true and verify round-trip through overview.
	saveRes := policyV2Request(t, server, http.MethodPost, "/rules", `{
		"id": "rr-block-pppoe",
		"name": "仅禁 PPPoE 保留 WG",
		"action": "block",
		"targetScope": "internet",
		"internetInterfaces": ["pppoe-out1"],
		"sourceScope": {"kind": "ip"},
		"subject": {"mode": "selected", "prefixes": ["10.0.0.50"]},
		"schedule": {"mode": "always"},
		"priority": 10,
		"enabled": true,
		"deferApply": true
	}`)
	if saveRes.Code != http.StatusOK {
		t.Fatalf("save custom internetInterfaces rule failed: status=%d body=%s", saveRes.Code, saveRes.Body.String())
	}
	ovRes := policyV2Request(t, server, http.MethodGet, "/overview", "")
	var ov struct {
		Rules []unifiedTrafficRuleResponse `json:"rules"`
	}
	if err := json.Unmarshal(ovRes.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if len(ov.Rules) != 1 || len(ov.Rules[0].InternetInterfaces) != 1 || ov.Rules[0].InternetInterfaces[0] != "pppoe-out1" {
		t.Fatalf("expected internetInterfaces round-trip in overview, got %+v", ov.Rules)
	}
}
