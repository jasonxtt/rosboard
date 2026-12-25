package store

import (
	"context"
	"strings"
	"testing"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/policyv2"
	"rosboard/internal/routeros"
	"rosboard/internal/subject"
)

func TestUnifiedTrafficRulesSchemaMigrationAndCRUD(t *testing.T) {
	ctx := context.Background()
	root, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer root.Close()
	device, err := root.OpenDevice("edge")
	if err != nil {
		t.Fatalf("open device: %v", err)
	}
	repo := device.PolicyRepository()
	accessRepo := device.AccessRepository()

	// Seed an egress, target list, one routing rule, and two access rules.
	egress, err := repo.SaveEgress(ctx, policyv2.Egress{
		ID: "eg-1", Name: "WAN1", Enabled: true, ListMode: policyv2.ListModeShared, FailureMode: "strict",
		Families: []policyv2.EgressFamily{{Family: policyv2.FamilyIPv4, Enabled: true, WANInterface: "pppoe-out1", RouteMode: "strict"}},
	})
	if err != nil {
		t.Fatalf("save egress: %v", err)
	}
	target, err := repo.SaveSource(ctx, policyv2.Source{ID: "tl-yt", Type: "manual", Kind: policyv2.KindDomain, Name: "YouTube", Enabled: true})
	if err != nil {
		t.Fatalf("save target list: %v", err)
	}
	routingRule, err := repo.SaveRoutingRule(ctx, policyv2.RoutingRule{
		ID:            "rr-1",
		Name:          "YouTube 走 WAN1",
		Action:        policyv2.RuleActionEgress,
		EgressID:      egress.ID,
		TargetScope:   policyv2.RuleTargetScopeTargets,
		TargetListIDs: []string{target.ID},
		SourceScope:   &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceInterface, Interfaces: []string{"bridge-lan"}},
		Subject:       policyv2.Subject{Mode: policyv2.SubjectModeAll},
		Priority:      10,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("save routing rule: %v", err)
	}

	// Create legacy access rules directly via AccessRepository.
	if _, err := accessRepo.SaveRule(ctx, accesscontrol.AccessRule{
		ID:          "ac-kids-net",
		Name:        "儿童平板夜间断网",
		Subject:     subject.Subject{Mode: subject.ModeSelected},
		TargetScope: accesscontrol.TargetScopeInternet,
		Schedule: accesscontrol.AccessSchedule{
			Mode:    accesscontrol.ScheduleModeWeekly,
			Windows: []accesscontrol.AccessTimeWindow{{Days: []string{"mon", "tue"}, Start: "21:00", End: "07:00"}},
		},
		Enabled: true,
	}, []accesscontrol.RuleMember{{
		RuleID: "ac-kids-net", TerminalID: "term-ipad", Binding: accesscontrol.BindingAuto, AnchorMAC: "AA:BB:CC:DD:EE:01",
		LastIPv4: []string{"10.0.0.50"},
	}}, "admin"); err != nil {
		t.Fatalf("save legacy access rule 1: %v", err)
	}
	if _, err := accessRepo.SaveRule(ctx, accesscontrol.AccessRule{
		ID:            "ac-all-yt",
		Name:          "全网禁 YouTube",
		Subject:       subject.Subject{Mode: subject.ModeAll},
		TargetScope:   accesscontrol.TargetScopeTargets,
		TargetListIDs: []string{target.ID},
		Schedule:      accesscontrol.AlwaysSchedule(),
		Enabled:       true,
	}, nil, "admin"); err != nil {
		t.Fatalf("save legacy access rule 2: %v", err)
	}

	// Trigger the one-time unified migration (run on startup and API open).
	if err := repo.EnsureUnifiedTrafficRulesMigrated(ctx); err != nil {
		t.Fatalf("migrate unified traffic rules: %v", err)
	}
	rules, err := repo.ListRoutingRules(ctx)
	if err != nil {
		t.Fatalf("list unified rules: %v", err)
	}
	if len(rules) != 3 {
		t.Fatalf("expected 3 unified rules after migration, got %d: %+v", len(rules), rules)
	}
	// Legacy access rules must appear BEFORE pre-existing routing rules.
	if rules[0].Action != policyv2.RuleActionBlock || rules[1].Action != policyv2.RuleActionBlock || rules[2].ID != routingRule.ID {
		t.Fatalf("expected migrated access rules before routing rules, got %+v", rules)
	}
	// Verify migrated schedule, internet scope, auto-follow member, and all-local source.
	var kidsRule, allYTRule policyv2.RoutingRule
	for _, r := range rules {
		switch r.ID {
		case "access-migrated:ac-kids-net":
			kidsRule = r
		case "access-migrated:ac-all-yt":
			allYTRule = r
		}
	}
	if kidsRule.TargetScope != policyv2.RuleTargetScopeInternet || kidsRule.EgressID != "" || !kidsRule.IsScheduled() {
		t.Fatalf("unexpected migrated kids rule: %+v", kidsRule)
	}
	if kidsRule.SourceScope == nil || kidsRule.SourceScope.Kind != policyv2.RoutingSourceDevice || len(kidsRule.Subject.Members) != 1 || kidsRule.Subject.Members[0].AnchorMAC != "AA:BB:CC:DD:EE:01" {
		t.Fatalf("unexpected migrated kids rule subject: %+v", kidsRule)
	}
	if allYTRule.SourceScope == nil || allYTRule.SourceScope.Kind != policyv2.RoutingSourceAll || len(allYTRule.TargetListIDs) != 1 || allYTRule.TargetListIDs[0] != target.ID {
		t.Fatalf("unexpected migrated all-yt rule: %+v", allYTRule)
	}

	// Verify idempotency and legacy archive retention.
	if migrated, err := repo.UnifiedTrafficRulesMigrated(ctx); err != nil || !migrated {
		t.Fatalf("expected unified migration marker=true, got %v err=%v", migrated, err)
	}
	legacyAccess, err := accessRepo.ListRules(ctx)
	if err != nil || len(legacyAccess) != 2 {
		t.Fatalf("expected legacy access_rules preserved for rollback safety, got %d err=%v", len(legacyAccess), err)
	}

	// Verify direct rule (nullable egress_id, internet target, all-local with exclusion, schedule).
	directRule, err := repo.SaveRoutingRule(ctx, policyv2.RoutingRule{
		ID:          "rr-direct",
		Name:        "家长直连放行",
		Action:      policyv2.RuleActionDirect,
		TargetScope: policyv2.RuleTargetScopeInternet,
		SourceScope: &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceAll, ExcludePrefixes: []string{"10.0.0.50"}},
		Subject:     policyv2.Subject{Mode: policyv2.SubjectModeAll},
		Schedule:    accesscontrol.AlwaysSchedule(),
		Priority:    5,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("save direct rule: %v", err)
	}
	if directRule.EgressID != "" || directRule.Action != policyv2.RuleActionDirect || directRule.TargetScope != policyv2.RuleTargetScopeInternet {
		t.Fatalf("unexpected direct rule saved: %+v", directRule)
	}

	// Verify atomic reorder.
	reordered, err := repo.ReorderRoutingRules(ctx, []string{routingRule.ID, directRule.ID, kidsRule.ID, allYTRule.ID})
	if err != nil {
		t.Fatalf("reorder rules: %v", err)
	}
	if len(reordered) != 4 || reordered[0].ID != routingRule.ID || reordered[0].Priority != 10 || reordered[3].ID != allYTRule.ID || reordered[3].Priority != 40 {
		t.Fatalf("unexpected reordered rules: %+v", reordered)
	}

	// Verify unified target consumer domains no longer report split access domain after migration.
	domains, err := repo.TargetConsumerDomains(ctx, target.ID)
	if err != nil {
		t.Fatalf("target consumer domains: %v", err)
	}
	if !domains.Routing || domains.Access {
		t.Fatalf("expected unified single routing domain for migrated target, got %+v", domains)
	}

	// Verify member resolution persistence.
	tx, err := repo.store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := saveRoutingRuleMemberResolutionsTx(ctx, tx, []accesscontrol.MemberResolution{{
		RuleID: kidsRule.ID, TerminalID: "term-ipad", AnchorMAC: "AA:BB:CC:DD:EE:01",
		IPv4: []string{"10.0.0.88"}, IPv6: []string{"fd00::88"},
	}}); err != nil {
		t.Fatalf("save member resolutions: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	reloadedKids, err := repo.GetRoutingRule(ctx, kidsRule.ID)
	if err != nil {
		t.Fatalf("reload kids rule: %v", err)
	}
	if len(reloadedKids.Subject.Members[0].LastIPv4) != 1 || reloadedKids.Subject.Members[0].LastIPv4[0] != "10.0.0.88" {
		t.Fatalf("expected updated last_ipv4 on unified rule member, got %+v", reloadedKids.Subject.Members[0])
	}
}

func TestUnifiedTrafficRulesMigrationRetiresLegacyAccessObjectsAndReorders(t *testing.T) {
	ctx := context.Background()
	root, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer root.Close()
	repo := root.PolicyRepository()
	accessRepo := root.AccessRepository()

	// Seed egress, traffic ingress, IP target list, a legacy access rule, and a routing rule.
	if _, err := repo.SaveTrafficIngress(ctx, []byte(`{"interfaceLists":["LAN"],"interfaces":[]}`)); err != nil {
		t.Fatal(err)
	}
	egress, err := repo.SaveEgress(ctx, policyv2.Egress{
		ID: "eg-wan1", Name: "WAN1", Enabled: true, ListMode: policyv2.ListModeShared, FailureMode: "strict",
		Families: []policyv2.EgressFamily{{Family: policyv2.FamilyIPv4, Enabled: true, Gateway: "198.51.100.1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := repo.SaveSource(ctx, policyv2.Source{ID: "tl-social", Type: "manual", Kind: policyv2.KindIP, Name: "Social", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SavePendingSourceVersion(ctx, policyv2.SourceVersion{
		ID: "tl-social-v1", SourceID: target.ID, SHA256: "social1", CompressedYAML: []byte("social"), State: "pending",
	}, []policyv2.SourceRule{{RuleType: "IP-CIDR", Domain: "203.0.113.0/24"}}); err != nil {
		t.Fatal(err)
	}
	routingRule, err := repo.SaveRoutingRule(ctx, policyv2.RoutingRule{
		ID:            "rr-parent-egress",
		Name:          "家长走 WAN1",
		Action:        policyv2.RuleActionEgress,
		EgressID:      egress.ID,
		TargetScope:   policyv2.RuleTargetScopeTargets,
		TargetListIDs: []string{target.ID},
		SourceScope:   &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceIP},
		Subject:       policyv2.Subject{Mode: policyv2.SubjectModeSelected, Prefixes: []string{"10.0.0.10"}},
		Priority:      10,
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	router := newPolicyV2FakeRouter()
	router.objects[routeros.MenuIPFirewallFilter] = map[string]routeros.RouterOSObject{
		"*base": {".id": "*base", "chain": "forward", "action": "accept", "comment": "existing user forward accept"},
	}
	router.order[routeros.MenuIPFirewallFilter] = []string{"*base"}

	scopeResolver := func() accesscontrol.Scope {
		return accesscontrol.Scope{
			Prefixes:        []accesscontrol.ScopePrefix{{CIDR: "10.0.0.0/24", Family: "ipv4", Interface: "bridge-lan"}},
			LocalInterfaces: []string{"bridge-lan"},
		}
	}

	// Step 1: Apply legacy routing + legacy access control so rb_ac_* objects live on RouterOS.
	manager := policyv2.NewManager(nil)
	if err := manager.RegisterApplier("default", &policyv2.Applier{
		Reader: router, Mutation: router, Repo: repo, Access: accessRepo, Scope: scopeResolver,
	}); err != nil {
		t.Fatal(err)
	}
	initialJob, err := manager.GenerateAndApply(ctx, "default", "routing-policy")
	if err != nil {
		t.Fatal(err)
	}
	if initialJob = waitPolicyV2Job(t, repo, initialJob.ID); initialJob.State != "committed" {
		t.Fatalf("initial routing apply failed: %#v", initialJob)
	}
	if _, err := accessRepo.SaveRule(ctx, accesscontrol.AccessRule{
		ID:            "ac-block-social",
		Name:          "全网禁 Social",
		Subject:       subject.Subject{Mode: subject.ModeAll},
		TargetScope:   accesscontrol.TargetScopeTargets,
		TargetListIDs: []string{target.ID},
		Schedule:      accesscontrol.AlwaysSchedule(),
		Enabled:       true,
	}, nil, "admin"); err != nil {
		t.Fatal(err)
	}
	legacyAccessPlan, err := manager.GeneratePlan(ctx, "default", "access-policy")
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyAccessPlan.Plan.Blockers) != 0 {
		t.Fatalf("legacy access plan blocked: %#v", legacyAccessPlan.Plan.Blockers)
	}
	legacyJob, err := manager.ApplyPlan(ctx, "default", legacyAccessPlan.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	if legacyJob = waitPolicyV2Job(t, repo, legacyJob.ID); legacyJob.State != "committed" {
		t.Fatalf("legacy access apply failed: %#v", legacyJob)
	}

	// Confirm legacy rbs_*_chain_* filter jump exists on RouterOS before unified migration.
	preFilters, err := router.List(ctx, routeros.MenuIPFirewallFilter, routeros.MutationQuery{})
	if err != nil {
		t.Fatal(err)
	}
	foundLegacyAccess := false
	for _, f := range preFilters {
		if strings.Contains(f["jump-target"], "_chain_") || strings.Contains(f["chain"], "_chain_") {
			foundLegacyAccess = true
			break
		}
	}
	if !foundLegacyAccess {
		t.Fatalf("expected legacy access _chain_ filter objects before migration, got %#v", preFilters)
	}

	// Step 2: Run unified migration and apply the unified plan.
	if err := repo.EnsureUnifiedTrafficRulesMigrated(ctx); err != nil {
		t.Fatal(err)
	}
	unifiedPlan, err := manager.GeneratePlan(ctx, "default", "routing-policy")
	if err != nil {
		t.Fatal(err)
	}
	if len(unifiedPlan.Plan.Blockers) != 0 {
		t.Fatalf("unified plan blocked: %#v", unifiedPlan.Plan.Blockers)
	}
	if unifiedPlan.Plan.Summary.Delete == 0 || unifiedPlan.Plan.Summary.Create == 0 {
		t.Fatalf("expected unified migration plan to delete legacy access objects and create traffic guard: %#v", unifiedPlan.Plan.Summary)
	}
	unifiedJob, err := manager.ApplyPlan(ctx, "default", unifiedPlan.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	if unifiedJob = waitPolicyV2Job(t, repo, unifiedJob.ID); unifiedJob.State != "committed" {
		t.Fatalf("unified migration apply failed: %#v", unifiedJob)
	}

	// Verify all legacy rb_ac_* filter objects were retired and traffic-guard jump is at top of forward.
	postFilters, err := router.List(ctx, routeros.MenuIPFirewallFilter, routeros.MutationQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(postFilters) == 0 || postFilters[0]["chain"] != "forward" || postFilters[0]["action"] != "jump" || !strings.HasPrefix(postFilters[0]["jump-target"], "rb_tfg_") {
		t.Fatalf("expected traffic-guard jump at top of forward chain, got %#v", postFilters)
	}
	for _, f := range postFilters {
		if strings.Contains(f["jump-target"], "_chain_") || strings.Contains(f["chain"], "_chain_") {
			t.Fatalf("legacy access _chain_ filter was not retired after unified apply: %#v", f)
		}
	}
	// Verify idempotency after unified apply.
	noopPlan, err := manager.GeneratePlan(ctx, "default", "routing-policy")
	if err != nil {
		t.Fatal(err)
	}
	if len(noopPlan.Plan.Operations) != 0 {
		t.Fatalf("unified reconcile is not idempotent: %#v", noopPlan.Plan.Operations)
	}

	// Step 3: Reorder via PolicyProposal so parent egress rule sits ABOVE migrated block rule.
	migratedBlockID := "access-migrated:ac-block-social"
	reorderPlan, err := manager.GeneratePlanWithOptions(ctx, "default", "routing-policy", policyv2.PlanOptions{
		Domain: policyv2.PolicyDomainRouting,
		Proposal: &policyv2.PolicyProposal{
			RuleOrder: []string{routingRule.ID, migratedBlockID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reorderPlan.Plan.Blockers) != 0 {
		t.Fatalf("reorder proposal plan blocked: %#v", reorderPlan.Plan.Blockers)
	}
	reorderJob, err := manager.ApplyPlanWithHash(ctx, "default", reorderPlan.PlanID, reorderPlan.PlanHash)
	if err != nil {
		t.Fatal(err)
	}
	if reorderJob = waitPolicyV2Job(t, repo, reorderJob.ID); reorderJob.State != "committed" {
		t.Fatalf("reorder proposal apply failed: %#v", reorderJob)
	}

	reorderedRules, err := repo.ListRoutingRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(reorderedRules) != 2 || reorderedRules[0].ID != routingRule.ID || reorderedRules[1].ID != migratedBlockID {
		t.Fatalf("unexpected persisted rule order after proposal commit: %+v", reorderedRules)
	}
	// Because egress rule now sits above block rule, rb_tfg_* must contain an action=return before the block's action=jump!
	guardFilters, err := router.List(ctx, routeros.MenuIPFirewallFilter, routeros.MutationQuery{})
	if err != nil {
		t.Fatal(err)
	}
	returnIdx, jumpIdx := -1, -1
	for i, f := range guardFilters {
		if !strings.HasPrefix(f["chain"], "rb_tfg_") {
			continue
		}
		if f["action"] == "return" && returnIdx == -1 {
			returnIdx = i
		}
		if f["action"] == "jump" && strings.HasPrefix(f["jump-target"], "rb_tfd_") && jumpIdx == -1 {
			jumpIdx = i
		}
	}
	if returnIdx == -1 || jumpIdx == -1 || returnIdx > jumpIdx {
		t.Fatalf("expected higher-priority egress return before lower-priority block jump in rb_tfg_*, got returnIdx=%d jumpIdx=%d filters=%#v", returnIdx, jumpIdx, guardFilters)
	}
}

func TestUnifiedTrafficRulesReconcileRefreshesAutoFollowMembers(t *testing.T) {
	ctx := context.Background()
	root, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer root.Close()
	repo := root.PolicyRepository()
	if err := repo.EnsureUnifiedTrafficRulesMigrated(ctx); err != nil {
		t.Fatal(err)
	}
	target, err := repo.SaveSource(ctx, policyv2.Source{ID: "tl-games", Type: "manual", Kind: policyv2.KindIP, Name: "Games", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SavePendingSourceVersion(ctx, policyv2.SourceVersion{
		ID: "tl-games-v1", SourceID: target.ID, SHA256: "games1", CompressedYAML: []byte("games"), State: "pending",
	}, []policyv2.SourceRule{{RuleType: "IP-CIDR", Domain: "198.51.100.0/24"}}); err != nil {
		t.Fatal(err)
	}
	rule, err := repo.SaveRoutingRule(ctx, policyv2.RoutingRule{
		ID:            "rr-kid-games",
		Name:          "儿童禁止游戏",
		Action:        policyv2.RuleActionBlock,
		TargetScope:   policyv2.RuleTargetScopeTargets,
		TargetListIDs: []string{target.ID},
		SourceScope:   &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceDevice},
		Subject: policyv2.Subject{
			Mode: policyv2.SubjectModeSelected,
			Members: []subject.Member{{
				TerminalID: "mac:aa:bb:cc:dd:ee:01",
				Binding:    subject.BindingAuto,
				AnchorMAC:  "AA:BB:CC:DD:EE:01",
			}},
		},
		Schedule: accesscontrol.AlwaysSchedule(),
		Priority: 10,
		Enabled:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	currentIP := "10.0.0.50"
	terminals := func() []accesscontrol.Terminal {
		return []accesscontrol.Terminal{{
			ID:          "mac:aa:bb:cc:dd:ee:01",
			DisplayName: "Kids iPad",
			MACAddress:  "AA:BB:CC:DD:EE:01",
			IPv4:        []string{currentIP},
		}}
	}
	router := newPolicyV2FakeRouter()
	manager := policyv2.NewManager(nil)
	if err := manager.RegisterApplier("default", &policyv2.Applier{
		Reader: router, Mutation: router, Repo: repo, Terminals: terminals,
	}); err != nil {
		t.Fatal(err)
	}

	// First apply resolves 10.0.0.50 and persists last_ipv4.
	job, err := manager.GenerateAndApply(ctx, "default", "routing-policy")
	if err != nil {
		t.Fatal(err)
	}
	if job = waitPolicyV2Job(t, repo, job.ID); job.State != "committed" {
		t.Fatalf("first apply failed: %#v", job)
	}
	reloaded, err := repo.GetRoutingRule(ctx, rule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Subject.Members) != 1 || len(reloaded.Subject.Members[0].LastIPv4) != 1 || reloaded.Subject.Members[0].LastIPv4[0] != "10.0.0.50" {
		t.Fatalf("expected persisted last_ipv4=10.0.0.50, got %+v", reloaded.Subject.Members)
	}

	// Simulate DHCP lease IP change -> ReconcileAccess refreshes unified auto-follow member!
	currentIP = "10.0.0.77"
	if err := manager.ReconcileAccess(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := repo.GetDeviceState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed := waitPolicyV2Job(t, repo, state.Job.ID); refreshed.State != "committed" {
		t.Fatalf("unified reconcile failed: %#v", refreshed)
	}
	reloaded, err = repo.GetRoutingRule(ctx, rule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Subject.Members[0].LastIPv4) != 1 || reloaded.Subject.Members[0].LastIPv4[0] != "10.0.0.77" {
		t.Fatalf("expected persisted last_ipv4=10.0.0.77 after reconcile, got %+v", reloaded.Subject.Members)
	}
	addrs, err := router.List(ctx, routeros.MenuIPFirewallAddressList, routeros.MutationQuery{})
	if err != nil {
		t.Fatal(err)
	}
	foundNew, foundOld := false, false
	for _, a := range addrs {
		if a["address"] == "10.0.0.77" {
			foundNew = true
		}
		if a["address"] == "10.0.0.50" {
			foundOld = true
		}
	}
	if !foundNew || foundOld {
		t.Fatalf("expected RouterOS address-list updated from 10.0.0.50 to 10.0.0.77, got %#v", addrs)
	}
}
