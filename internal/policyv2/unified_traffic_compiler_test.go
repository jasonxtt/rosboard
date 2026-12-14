package policyv2

import (
	"context"
	"strings"
	"testing"
	"time"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/routeros"
)

type fakeUnifiedRoutingRepo struct {
	egresses       []Egress
	sources        []Source
	rulesByVersion map[string][]SourceRule
	routingRules   []RoutingRule
}

func newFakeRoutingRepo() *fakeUnifiedRoutingRepo {
	return &fakeUnifiedRoutingRepo{rulesByVersion: map[string][]SourceRule{}}
}

func (r *fakeUnifiedRoutingRepo) DeviceID() string { return "dev-1" }
func (r *fakeUnifiedRoutingRepo) ManagerInstanceID(context.Context) (string, error) {
	return "mgr-1", nil
}
func (r *fakeUnifiedRoutingRepo) ListEgresses(context.Context) ([]Egress, error) {
	return append([]Egress(nil), r.egresses...), nil
}
func (r *fakeUnifiedRoutingRepo) GetEgress(_ context.Context, id string) (Egress, error) {
	for _, e := range r.egresses {
		if e.ID == id {
			return e, nil
		}
	}
	return Egress{}, ErrEgressNotFound
}
func (r *fakeUnifiedRoutingRepo) SaveEgress(context.Context, Egress) (Egress, error) {
	return Egress{}, nil
}
func (r *fakeUnifiedRoutingRepo) DeleteEgress(context.Context, string, int64) error { return nil }
func (r *fakeUnifiedRoutingRepo) ListSources(context.Context, string) ([]Source, error) {
	return append([]Source(nil), r.sources...), nil
}
func (r *fakeUnifiedRoutingRepo) GetSource(_ context.Context, id string) (Source, error) {
	for _, s := range r.sources {
		if s.ID == id {
			return s, nil
		}
	}
	return Source{}, ErrSourceNotFound
}
func (r *fakeUnifiedRoutingRepo) SaveSource(context.Context, Source) (Source, error) {
	return Source{}, nil
}
func (r *fakeUnifiedRoutingRepo) DeleteSource(context.Context, string, int64) error { return nil }
func (r *fakeUnifiedRoutingRepo) SavePendingSourceVersion(context.Context, SourceVersion, []SourceRule) error {
	return nil
}
func (r *fakeUnifiedRoutingRepo) SaveSourceRefresh(context.Context, Source, SourceRefresh, time.Time) error {
	return nil
}
func (r *fakeUnifiedRoutingRepo) ListSourceVersions(context.Context, string) ([]SourceVersion, error) {
	return nil, nil
}
func (r *fakeUnifiedRoutingRepo) ListSourceRules(_ context.Context, versionID string, _ RuleQuery) ([]SourceRule, bool, error) {
	return append([]SourceRule(nil), r.rulesByVersion[versionID]...), false, nil
}
func (r *fakeUnifiedRoutingRepo) GetDeviceState(context.Context) (DeviceState, error) {
	return DeviceState{DeviceID: "dev-1", TrafficIngress: []byte(`{}`)}, nil
}
func (r *fakeUnifiedRoutingRepo) SaveTrafficIngress(context.Context, []byte) (DeviceState, error) {
	return DeviceState{}, nil
}
func (r *fakeUnifiedRoutingRepo) SaveApplyJob(context.Context, ApplyJob) error { return nil }
func (r *fakeUnifiedRoutingRepo) GetApplyJob(context.Context, string) (ApplyJob, error) {
	return ApplyJob{}, ErrJobNotFound
}
func (r *fakeUnifiedRoutingRepo) CommitApply(context.Context, int64, int64, string, ApplyJob, []accesscontrol.MemberResolution, bool) error {
	return nil
}
func (r *fakeUnifiedRoutingRepo) EnsureRoutingRulesMigrated(context.Context) error { return nil }
func (r *fakeUnifiedRoutingRepo) RoutingAuthority(context.Context) (string, error) {
	return RoutingRuleAuthorityV1, nil
}
func (r *fakeUnifiedRoutingRepo) ListRoutingRules(context.Context) ([]RoutingRule, error) {
	return append([]RoutingRule(nil), r.routingRules...), nil
}
func (r *fakeUnifiedRoutingRepo) GetRoutingRule(_ context.Context, id string) (RoutingRule, error) {
	for _, rule := range r.routingRules {
		if rule.ID == id {
			return rule, nil
		}
	}
	return RoutingRule{}, ErrRoutingRuleNotFound
}
func (r *fakeUnifiedRoutingRepo) SaveRoutingRule(context.Context, RoutingRule) (RoutingRule, error) {
	return RoutingRule{}, nil
}
func (r *fakeUnifiedRoutingRepo) DeleteRoutingRule(context.Context, string, int64) error { return nil }

type fakeRoutingReader struct {
	byMenu map[routeros.ReadMenu][]routeros.RouterOSObject
}

func (r fakeRoutingReader) PolicyList(_ context.Context, menu routeros.ReadMenu, _ []string) ([]routeros.RouterOSObject, error) {
	return append([]routeros.RouterOSObject(nil), r.byMenu[menu]...), nil
}

func TestUnifiedTrafficCompilerSharedDNSAndScheduledBlockAboveEgress(t *testing.T) {
	repo := newFakeRoutingRepo()
	repo.egresses = []Egress{{
		ID: "wan-a", Name: "专线 A", Enabled: true, ListMode: ListModeShared, FailureMode: "strict",
		DNSUpstream: "1.1.1.1", FakeAlias: "198.18.0.53",
		Families: []EgressFamily{{Family: FamilyIPv4, Enabled: true, WANInterface: "pppoe-out1", Gateway: "pppoe-out1", RouteMode: "strict"}},
	}}
	repo.sources = []Source{{
		ID: "tl-yt", Type: "manual", Kind: KindDomain, Name: "YouTube", Enabled: true, ActiveVersionID: "v1",
	}}
	repo.rulesByVersion["v1"] = []SourceRule{{VersionID: "v1", RuleType: "DOMAIN-SUFFIX", Domain: "youtube.com"}}
	repo.routingRules = []RoutingRule{
		{
			ID: "r-parent-direct", Name: "家长手机直连", Action: RuleActionDirect,
			SourceScope:   &RoutingSourceScope{Kind: RoutingSourceIP},
			Subject:       Subject{Mode: SubjectModeSelected, Prefixes: []string{"10.0.0.20/32"}},
			TargetScope:   RuleTargetScopeTargets, TargetListIDs: []string{"tl-yt"},
			Schedule:      accesscontrol.AlwaysSchedule(), Priority: 10, Enabled: true,
		},
		{
			ID: "r-kids-block", Name: "孩子平板晚间禁 YouTube", Action: RuleActionBlock,
			SourceScope:   &RoutingSourceScope{Kind: RoutingSourceIP},
			Subject:       Subject{Mode: SubjectModeSelected, Prefixes: []string{"10.0.0.50/32"}},
			TargetScope:   RuleTargetScopeTargets, TargetListIDs: []string{"tl-yt"},
			Schedule: accesscontrol.AccessSchedule{
				Mode:    accesscontrol.ScheduleModeWeekly,
				Windows: []accesscontrol.AccessTimeWindow{{Days: []string{"mon", "tue"}, Start: "21:00", End: "07:00"}},
			},
			Priority: 20, Enabled: true,
		},
		{
			ID: "r-all-egress", Name: "全网 YouTube 走专线 A", Action: RuleActionEgress, EgressID: "wan-a",
			SourceScope:   &RoutingSourceScope{Kind: RoutingSourceAll, ExcludePrefixes: []string{"10.0.0.99/32"}},
			Subject:       Subject{Mode: SubjectModeExcluded, Prefixes: []string{"10.0.0.99/32"}},
			TargetScope:   RuleTargetScopeTargets, TargetListIDs: []string{"tl-yt"},
			Schedule:      accesscontrol.AlwaysSchedule(), Priority: 30, Enabled: true,
		},
	}

	reader := fakeRoutingReader{
		byMenu: map[routeros.ReadMenu][]routeros.RouterOSObject{
			routeros.ReadMenuInterface: {{".id": "*1", "name": "pppoe-out1", "type": "pppoe-out", "running": "true", "disabled": "false"}},
			routeros.ReadMenuIPRoute:   {{".id": "*r1", "dst-address": "0.0.0.0/0", "gateway": "pppoe-out1", "active": "true", "disabled": "false"}},
		},
	}
	scope := accesscontrol.Scope{Prefixes: []accesscontrol.ScopePrefix{{CIDR: "10.0.0.0/24", Family: "ipv4", Interface: "bridge-lan"}}}

	desired, err := buildDesiredForDomainWithTargetScope(
		context.Background(), repo, reader, nil,
		func() []accesscontrol.Terminal { return nil },
		func() accesscontrol.Scope { return scope },
		nil, PolicyDomainRouting, nil,
	)
	if err != nil {
		t.Fatalf("build unified desired: %v", err)
	}
	if len(desired.Blockers) != 0 {
		t.Fatalf("expected zero blockers for scheduled block + egress sharing same domain target, got %+v", desired.Blockers)
	}

	// 1. Exactly ONE DNS Static entry using wan-a's clean forwarder.
	var dnsStatics []DesiredObject
	for _, obj := range desired.Objects {
		if obj.Menu == string(routeros.MenuIPDNSStatic) {
			dnsStatics = append(dnsStatics, obj)
		}
	}
	if len(dnsStatics) != 1 || dnsStatics[0].Fields["name"] != "youtube.com" {
		t.Fatalf("expected 1 shared DNS static for youtube.com, got %+v", dnsStatics)
	}
	sharedList := dnsStatics[0].Fields["address-list"]
	if !strings.HasPrefix(sharedList, "rb_rt_") {
		t.Fatalf("expected rb_rt_* shared target list, got %q", sharedList)
	}

	// 2. Verify mangle prerouting order: direct accept (P10) -> egress mark-connection (P30) -> scheduled block rb_nf (trailing) -> mark-routing.
	var mangleIDs []string
	var directFound, egressConnFound, noFastTrackFound, markRoutingFound bool
	for _, obj := range desired.Objects {
		if obj.Menu != string(routeros.MenuIPFirewallMangle) || obj.Fields["chain"] != "prerouting" {
			continue
		}
		mangleIDs = append(mangleIDs, obj.LogicalID)
		switch {
		case strings.HasPrefix(obj.LogicalID, "routing-rule-direct:r-parent-direct:"):
			directFound = true
			if obj.Fields["action"] != "accept" || obj.Fields["dst-address-list"] != sharedList {
				t.Fatalf("unexpected direct mangle rule: %+v", obj)
			}
		case strings.HasPrefix(obj.LogicalID, "routing-rule-connection:r-all-egress:"):
			egressConnFound = true
			if obj.Fields["dst-address-list"] != sharedList {
				t.Fatalf("egress rule must share %q, got %q", sharedList, obj.Fields["dst-address-list"])
			}
		case strings.HasPrefix(obj.LogicalID, "traffic-sched-nofasttrack:r-kids-block:"):
			noFastTrackFound = true
			if obj.Fields["time"] != "" || !strings.HasPrefix(obj.Fields["new-connection-mark"], "rb_nf_") || obj.Fields["dst-address-list"] != sharedList {
				t.Fatalf("unexpected scheduled-block no-fasttrack rule: %+v", obj)
			}
		case strings.HasPrefix(obj.LogicalID, "routing-rule-routing:wan-a:"):
			markRoutingFound = true
		}
	}
	if !directFound || !egressConnFound || !noFastTrackFound || !markRoutingFound {
		t.Fatalf("missing expected mangle rules (direct=%v egress=%v nf=%v routing=%v): %v", directFound, egressConnFound, noFastTrackFound, markRoutingFound, mangleIDs)
	}
	indexOfPrefix := func(prefix string) int {
		for i, id := range mangleIDs {
			if strings.HasPrefix(id, prefix) {
				return i
			}
		}
		return -1
	}
	if !(indexOfPrefix("routing-rule-direct:") < indexOfPrefix("routing-rule-connection:") &&
		indexOfPrefix("routing-rule-connection:") < indexOfPrefix("traffic-sched-nofasttrack:") &&
		indexOfPrefix("traffic-sched-nofasttrack:") < indexOfPrefix("routing-rule-routing:")) {
		t.Fatalf("wrong mangle prerouting order: %v", mangleIDs)
	}

	// 3. Verify filter guard chain: top jump -> parent direct return (P10) -> kids block jump with time= (P20) -> shared deny chain.
	var filterIDs []string
	var jumpFound, allowReturnFound, blockJumpFound, denyTCPFound bool
	for _, obj := range desired.Objects {
		if obj.Menu != string(routeros.MenuIPFirewallFilter) {
			continue
		}
		filterIDs = append(filterIDs, obj.LogicalID)
		switch {
		case obj.LogicalID == "traffic-guard:jump:ipv4":
			jumpFound = true
		case strings.HasPrefix(obj.LogicalID, "traffic-guard:allow:r-parent-direct:"):
			allowReturnFound = true
			if obj.Fields["action"] != "return" {
				t.Fatalf("expected action=return for higher-priority direct rule, got %+v", obj)
			}
		case strings.HasPrefix(obj.LogicalID, "traffic-guard:rule:r-kids-block:"):
			blockJumpFound = true
			if obj.Fields["time"] == "" || obj.Fields["action"] != "jump" {
				t.Fatalf("expected scheduled jump to deny chain, got %+v", obj)
			}
		case obj.LogicalID == "traffic-guard:deny:ipv4:tcp":
			denyTCPFound = true
			if obj.Fields["action"] != "reject" || obj.Fields["reject-with"] != "tcp-reset" {
				t.Fatalf("expected tcp-reset deny rule, got %+v", obj)
			}
		}
	}
	if !jumpFound || !allowReturnFound || !blockJumpFound || !denyTCPFound {
		t.Fatalf("missing expected filter guard rules (jump=%v allow=%v block=%v deny=%v): %v", jumpFound, allowReturnFound, blockJumpFound, denyTCPFound, filterIDs)
	}
}

func TestUnifiedTrafficCompilerInternetTargetAcrossAllActions(t *testing.T) {
	repo := newFakeRoutingRepo()
	repo.egresses = []Egress{{
		ID: "wan-b", Name: "旁路由", Enabled: true, ListMode: ListModeShared, FailureMode: "strict",
		Families: []EgressFamily{{Family: FamilyIPv4, Enabled: true, WANSource: "next-hop", Gateway: "10.0.0.2", RouteMode: "strict"}},
	}}
	repo.routingRules = []RoutingRule{
		{
			ID: "r-block-inet", Name: "某设备禁全网", Action: RuleActionBlock,
			SourceScope: &RoutingSourceScope{Kind: RoutingSourceIP},
			Subject:     Subject{Mode: SubjectModeSelected, Prefixes: []string{"10.0.0.60/32"}},
			TargetScope: RuleTargetScopeInternet, Priority: 10, Enabled: true,
		},
		{
			ID: "r-egress-inet", Name: "AppleTV 全局走旁路由", Action: RuleActionEgress, EgressID: "wan-b",
			SourceScope: &RoutingSourceScope{Kind: RoutingSourceIP},
			Subject:     Subject{Mode: SubjectModeSelected, Prefixes: []string{"10.0.0.70/32"}},
			TargetScope: RuleTargetScopeInternet,
			Schedule: accesscontrol.AccessSchedule{
				Mode:    accesscontrol.ScheduleModeWeekly,
				Windows: []accesscontrol.AccessTimeWindow{{Days: []string{"sat", "sun"}, Start: "09:00", End: "18:00"}},
			},
			Priority: 20, Enabled: true,
		},
	}
	reader := fakeRoutingReader{
		byMenu: map[routeros.ReadMenu][]routeros.RouterOSObject{
			routeros.ReadMenuInterface: {{".id": "*1", "name": "pppoe-out1", "type": "pppoe-out", "running": "true", "disabled": "false"}},
			routeros.ReadMenuIPRoute:   {{".id": "*r1", "dst-address": "0.0.0.0/0", "gateway": "pppoe-out1", "active": "true", "disabled": "false"}},
		},
	}
	scope := accesscontrol.Scope{Prefixes: []accesscontrol.ScopePrefix{{CIDR: "10.0.0.0/24", Family: "ipv4", Interface: "bridge-lan"}}}

	desired, err := buildDesiredForDomainWithTargetScope(
		context.Background(), repo, reader, nil,
		func() []accesscontrol.Terminal { return nil },
		func() accesscontrol.Scope { return scope },
		nil, PolicyDomainRouting, nil,
	)
	if err != nil {
		t.Fatalf("build internet unified desired: %v", err)
	}
	if len(desired.Blockers) != 0 {
		t.Fatalf("unexpected blockers: %+v", desired.Blockers)
	}

	var localFound, blockGuardFound, egressInetFound, blockWANFound bool
	for _, obj := range desired.Objects {
		switch {
		case strings.HasPrefix(obj.LogicalID, "traffic-local:ipv4:"):
			localFound = true
		case strings.HasPrefix(obj.LogicalID, "routing-rule-block-guard:r-block-inet:ipv4:internet"):
			blockGuardFound = true
			if obj.Fields["action"] != "accept" || !strings.HasPrefix(obj.Fields["dst-address-list"], "!rb_loc_") {
				t.Fatalf("unexpected block-guard mangle rule: %+v", obj)
			}
		case strings.HasPrefix(obj.LogicalID, "routing-rule-connection:r-egress-inet:ipv4:internet"):
			egressInetFound = true
			if !strings.HasPrefix(obj.Fields["dst-address-list"], "!rb_loc_") || obj.Fields["time"] == "" {
				t.Fatalf("expected !rb_loc_* and time= on scheduled internet egress rule: %+v", obj)
			}
		case strings.HasPrefix(obj.LogicalID, "traffic-guard:rule:r-block-inet:ipv4:internet:out"):
			blockWANFound = true
			if obj.Fields["out-interface"] != "pppoe-out1" || !strings.HasPrefix(obj.Fields["dst-address-list"], "!rb_loc_") {
				t.Fatalf("expected WAN out-interface=pppoe-out1 and !rb_loc_* on block internet rule, got %+v", obj)
			}
		}
	}
	if !localFound || !blockGuardFound || !egressInetFound || !blockWANFound {
		t.Fatalf("missing expected internet objects: local=%v blockGuard=%v egressInet=%v blockWAN=%v", localFound, blockGuardFound, egressInetFound, blockWANFound)
	}
}

func TestUnifiedTrafficCompilerBlockOnlyDomainUsesDefaultDNSForwarder(t *testing.T) {
	repo := newFakeRoutingRepo()
	repo.sources = []Source{{
		ID: "tl-ads", Type: "manual", Kind: KindDomain, Name: "广告拦截", Enabled: true, ActiveVersionID: "v1",
	}}
	repo.rulesByVersion["v1"] = []SourceRule{{VersionID: "v1", RuleType: "DOMAIN-SUFFIX", Domain: "ads.example"}}
	repo.routingRules = []RoutingRule{{
		ID: "r-block-ads", Name: "全网禁广告", Action: RuleActionBlock,
		SourceScope:   &RoutingSourceScope{Kind: RoutingSourceAll},
		Subject:       Subject{Mode: SubjectModeAll},
		TargetScope:   RuleTargetScopeTargets, TargetListIDs: []string{"tl-ads"},
		Schedule:      accesscontrol.AlwaysSchedule(), Priority: 10, Enabled: true,
	}}
	reader := fakeRoutingReader{
		byMenu: map[routeros.ReadMenu][]routeros.RouterOSObject{
			routeros.ReadMenuIPDNS: {{".id": "*dns", "servers": "223.5.5.5"}},
		},
	}
	scope := accesscontrol.Scope{Prefixes: []accesscontrol.ScopePrefix{{CIDR: "192.168.88.0/24", Family: "ipv4", Interface: "bridge"}}}

	desired, err := buildDesiredForDomainWithTargetScope(
		context.Background(), repo, reader, nil,
		func() []accesscontrol.Terminal { return nil },
		func() accesscontrol.Scope { return scope },
		nil, PolicyDomainRouting, nil,
	)
	if err != nil {
		t.Fatalf("build block-only domain desired: %v", err)
	}
	if len(desired.Blockers) != 0 {
		t.Fatalf("unexpected blockers: %+v", desired.Blockers)
	}
	var forwarderFound, staticFound, guardFound bool
	for _, obj := range desired.Objects {
		if obj.LogicalID == "traffic-default-forwarder" && obj.Fields["dns-servers"] == "223.5.5.5" {
			forwarderFound = true
		}
		if obj.Menu == string(routeros.MenuIPDNSStatic) && obj.Fields["name"] == "ads.example" {
			staticFound = true
		}
		if strings.HasPrefix(obj.LogicalID, "traffic-guard:rule:r-block-ads:ipv4:target:tl-ads:out") {
			guardFound = true
		}
	}
	if !forwarderFound || !staticFound || !guardFound {
		t.Fatalf("missing expected block-only domain objects: forwarder=%v static=%v guard=%v", forwarderFound, staticFound, guardFound)
	}
}

func TestUnifiedTrafficCompilerInternetBlockProtectsWGMeshAndSupportsCustomInterfaces(t *testing.T) {
	repo := newFakeRoutingRepo()
	repo.egresses = []Egress{{
		ID: "eg-wg", Name: "WG 出海", Enabled: true, ListMode: ListModeShared, FailureMode: "strict",
		Families: []EgressFamily{{Family: FamilyIPv4, Enabled: true, WANInterface: "wg0", Gateway: "wg0", RouteMode: "strict"}},
	}}
	// Rule 1: Block internet on pppoe-out1 ONLY (explicitly allowing wg0).
	// Rule 2: Below it, route same client to wg0 egress (must NOT be blocked by routing-rule-block-guard).
	// Rule 3: Multi-interface custom block on ["pppoe-out1", "pppoe-out2"].
	repo.routingRules = []RoutingRule{
		{
			ID: "r-block-pppoe-only", Name: "禁 PPPoE 放行 WG", Action: RuleActionBlock,
			SourceScope:        &RoutingSourceScope{Kind: RoutingSourceIP},
			Subject:            Subject{Mode: SubjectModeSelected, Prefixes: []string{"10.0.0.50/32"}},
			TargetScope:        RuleTargetScopeInternet,
			InternetInterfaces: []string{"pppoe-out1"},
			Schedule:           accesscontrol.AlwaysSchedule(), Priority: 10, Enabled: true,
		},
		{
			ID: "r-wg-egress", Name: "走 WG", Action: RuleActionEgress, EgressID: "eg-wg",
			SourceScope: &RoutingSourceScope{Kind: RoutingSourceIP},
			Subject:     Subject{Mode: SubjectModeSelected, Prefixes: []string{"10.0.0.50/32"}},
			TargetScope: RuleTargetScopeInternet,
			Schedule:    accesscontrol.AlwaysSchedule(), Priority: 20, Enabled: true,
		},
		{
			ID: "r-block-dual-wan", Name: "禁双拨宽带", Action: RuleActionBlock,
			SourceScope:        &RoutingSourceScope{Kind: RoutingSourceIP},
			Subject:            Subject{Mode: SubjectModeSelected, Prefixes: []string{"10.0.0.60/32"}},
			TargetScope:        RuleTargetScopeInternet,
			InternetInterfaces: []string{"pppoe-out1", "pppoe-out2"},
			Schedule:           accesscontrol.AlwaysSchedule(), Priority: 30, Enabled: true,
		},
	}

	reader := fakeRoutingReader{
		byMenu: map[routeros.ReadMenu][]routeros.RouterOSObject{
			routeros.ReadMenuInterface: {
				{"name": "bridge", "type": "bridge", "running": "true", "disabled": "false"},
				{"name": "pppoe-out1", "type": "pppoe-out", "running": "true", "disabled": "false"},
				{"name": "pppoe-out2", "type": "pppoe-out", "running": "true", "disabled": "false"},
				{"name": "wg0", "type": "wg", "running": "true", "disabled": "false"},
			},
			// Note: both pppoe-out1 and wg0 carry default routes, proving custom selection isolates pppoe-out1 only.
			routeros.ReadMenuIPRoute: {
				{"dst-address": "0.0.0.0/0", "gateway": "pppoe-out1", "immediate-gw": "pppoe-out1", "active": "true", "routing-table": "main"},
				{"dst-address": "0.0.0.0/0", "gateway": "wg0", "immediate-gw": "wg0", "active": "true", "routing-table": "wg-table"},
			},
		},
	}
	scope := accesscontrol.Scope{
		Prefixes:        []accesscontrol.ScopePrefix{{CIDR: "10.0.0.0/24", Family: "ipv4", Interface: "bridge"}},
		LocalInterfaces: []string{"bridge"},
	}

	desired, err := buildDesiredForDomainWithTargetScope(
		context.Background(), repo, reader, nil,
		func() []accesscontrol.Terminal { return nil },
		func() accesscontrol.Scope { return scope },
		nil, PolicyDomainRouting, nil,
	)
	if err != nil {
		t.Fatalf("build custom internet interfaces desired: %v", err)
	}
	if len(desired.Blockers) != 0 {
		t.Fatalf("unexpected blockers: %+v", desired.Blockers)
	}

	var hasCGNATLocal, hasSingleOut, hasSingleIn, hasMultiList, hasMultiOut bool
	for _, obj := range desired.Objects {
		switch {
		case obj.LogicalID == "traffic-local:ipv4:100.64.0.0/10":
			hasCGNATLocal = true
		case strings.HasPrefix(obj.LogicalID, "routing-rule-block-guard:r-block-pppoe-only"):
			t.Fatalf("custom-interface block must not emit routing-rule-block-guard blocking lower wg0 egress: %+v", obj)
		case obj.LogicalID == "traffic-guard:rule:r-block-pppoe-only:ipv4:internet:out":
			hasSingleOut = true
			if obj.Fields["out-interface"] != "pppoe-out1" || !strings.HasPrefix(obj.Fields["dst-address-list"], "!rb_loc_") {
				t.Fatalf("unexpected single custom-interface out guard: %+v", obj)
			}
		case obj.LogicalID == "traffic-guard:rule:r-block-pppoe-only:ipv4:internet:in":
			hasSingleIn = true
			if obj.Fields["in-interface"] != "pppoe-out1" || !strings.HasPrefix(obj.Fields["src-address-list"], "!rb_loc_") {
				t.Fatalf("unexpected single custom-interface in guard: %+v", obj)
			}
		case obj.LogicalID == "traffic-rule-egress:list:r-block-dual-wan":
			hasMultiList = true
		case obj.LogicalID == "traffic-guard:rule:r-block-dual-wan:ipv4:internet:out":
			hasMultiOut = true
			if !strings.HasPrefix(obj.Fields["out-interface-list"], "rb_ri_") || !strings.HasPrefix(obj.Fields["dst-address-list"], "!rb_loc_") {
				t.Fatalf("unexpected multi custom-interface out guard: %+v", obj)
			}
		}
	}
	if !hasCGNATLocal || !hasSingleOut || !hasSingleIn || !hasMultiList || !hasMultiOut {
		t.Fatalf("missing expected custom internet block objects: cgnat=%v singleOut=%v singleIn=%v multiList=%v multiOut=%v",
			hasCGNATLocal, hasSingleOut, hasSingleIn, hasMultiList, hasMultiOut)
	}

	// Missing custom interface must produce an explicit blocker.
	repo.routingRules = []RoutingRule{{
		ID: "r-block-bad", Name: "无效出口阻断", Action: RuleActionBlock,
		SourceScope:        &RoutingSourceScope{Kind: RoutingSourceIP},
		Subject:            Subject{Mode: SubjectModeSelected, Prefixes: []string{"10.0.0.50/32"}},
		TargetScope:        RuleTargetScopeInternet,
		InternetInterfaces: []string{"pppoe-missing"},
		Schedule:           accesscontrol.AlwaysSchedule(), Priority: 10, Enabled: true,
	}}
	badDesired, err := buildDesiredForDomainWithTargetScope(
		context.Background(), repo, reader, nil,
		func() []accesscontrol.Terminal { return nil },
		func() accesscontrol.Scope { return scope },
		nil, PolicyDomainRouting, nil,
	)
	if err != nil {
		t.Fatalf("build bad custom interface desired: %v", err)
	}
	foundBlocker := false
	for _, b := range badDesired.Blockers {
		if b.Code == "traffic_rule_internet_interface_unavailable" {
			foundBlocker = true
		}
	}
	if !foundBlocker {
		t.Fatalf("expected traffic_rule_internet_interface_unavailable blocker, got %+v", badDesired.Blockers)
	}
}
