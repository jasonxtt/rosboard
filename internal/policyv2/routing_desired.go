package policyv2

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/routeros"
	"rosboard/internal/subject"
)

type routingTargetProjection struct {
	id                    string
	source                Source
	rules                 []SourceRule
	plainRules            []SourceRule
	keywordRules          []SourceRule
	list                  string
	keywordList           string
	active                bool
	plainActive           bool
	keywordActive         bool
	keywordPriority       int
	keywordRuleID         string
	keywordPriorityActive bool
	keywordPrioritySet    bool
}

type routingExecutionGroup struct {
	boundary        string
	subjectList     string
	ingressList     string
	inInterface     string
	inInterfaceList string
	mark            string
	logicalID       string
	enabled         bool
}

// routingSourceMatcher is the small compiler output used by the mangle
// materializer. It is intentionally not a public expression tree: Slice 2
// supports one source selector per rule while preserving the legacy
// Subject+TrafficIngress projections for old rules.
type routingSourceMatcher struct {
	boundary        string
	subjectList     string
	ingressList     string
	inInterface     string
	inInterfaceList string
}

type routingSubjectFamilyResolution struct {
	addresses         []string
	unresolvedMembers []string
	memberWarnings    []string
}

// routingDNSStaticEntry is a deferred managed RouterOS DNS Static matcher.
// All routing DNS Statics are collected first and emitted in one globally
// sorted pass so the desired Order — and therefore the RouterOS first-match
// sequence after create/move convergence — follows the effective projection
// DNS priority instead of the per-egress build order.
type routingDNSStaticEntry struct {
	priority  int
	ruleID    string
	keyword   bool
	egressID  string
	targetID  string
	ruleType  string
	domain    string
	logicalID string
	label     string
	fields    map[string]string
	// egressName and targetName carry display names for merge warnings;
	// they never take part in the RouterOS fields or the desired identity.
	egressName string
	targetName string
}

type routingConnectionOrder struct {
	priority int
	ruleID   string
	ruleName string
}

func buildRoutingDesired(ctx context.Context, result *DesiredResult, add func(string, routeros.MutationMenu, string, string, map[string]string), repository Repository, reader PolicyReader, managerID, deviceID string, defaultIngress TrafficIngressScope, allowDefaultIngress bool, egresses []Egress, sources []Source, rules []RoutingRule, terminals []accesscontrol.Terminal) error {
	return buildRoutingDesiredWithOptions(ctx, result, add, repository, reader, managerID, deviceID, defaultIngress, allowDefaultIngress, egresses, sources, rules, terminals, accesscontrol.Scope{}, nil, nil)
}

func buildRoutingDesiredWithTargetScope(ctx context.Context, result *DesiredResult, add func(string, routeros.MutationMenu, string, string, map[string]string), repository Repository, reader PolicyReader, managerID, deviceID string, defaultIngress TrafficIngressScope, allowDefaultIngress bool, egresses []Egress, sources []Source, rules []RoutingRule, terminals []accesscontrol.Terminal, targetScope map[string]bool) error {
	return buildRoutingDesiredWithOptions(ctx, result, add, repository, reader, managerID, deviceID, defaultIngress, allowDefaultIngress, egresses, sources, rules, terminals, accesscontrol.Scope{}, nil, targetScope)
}

func buildRoutingDesiredWithOptions(
	ctx context.Context,
	result *DesiredResult,
	add func(string, routeros.MutationMenu, string, string, map[string]string),
	repository Repository,
	reader PolicyReader,
	managerID, deviceID string,
	defaultIngress TrafficIngressScope,
	allowDefaultIngress bool,
	egresses []Egress,
	sources []Source,
	rules []RoutingRule,
	terminals []accesscontrol.Terminal,
	scope accesscontrol.Scope,
	selectedInternetEgresses map[string][]string,
	targetScope map[string]bool,
) error {
	terminals = RoutingUsableTerminals(terminals)
	egressByID := make(map[string]Egress, len(egresses))
	for _, egress := range egresses {
		egressByID[egress.ID] = egress
	}
	sourceByID := make(map[string]Source, len(sources))
	for _, source := range sources {
		sourceByID[source.ID] = source
	}
	sortedRules := sortedRoutingRules(rules)
	conflictRules := routingRulesWithTerminalEvidence(sortedRules, terminals)
	targetIDs := make(map[string]bool)
	for _, rule := range sortedRules {
		if rule.IsInternetTarget() {
			continue
		}
		for _, targetID := range rule.TargetListIDs {
			targetIDs[targetID] = true
		}
	}
	targetRules := make(map[string][]SourceRule, len(targetIDs))
	targetKinds := make(map[string]string, len(targetIDs))
	for _, targetID := range sortedBoolKeys(targetIDs) {
		source, ok := sourceByID[targetID]
		if !ok || source.PendingDeletion {
			targetKinds[targetID] = ""
			continue
		}
		targetKinds[targetID] = source.Kind
		versionID := targetVersionForPlan(source, targetScope)
		if versionID == "" {
			continue
		}
		content, err := allRules(ctx, repository, versionID)
		if err != nil {
			return err
		}
		targetRules[targetID] = content
		if targetPromotionAllowed(source.ID, targetScope) {
			appendTargetPromotion(&result.TargetPromotions, targetID, source.PendingVersionID)
		}
	}
	ingressLists, ingressReady := buildRoutingIngressProjections(result, add, managerID, deviceID, defaultIngress, allowDefaultIngress, sortedRules)
	for ruleIndex := range conflictRules {
		filteredTargets := make([]string, 0, len(conflictRules[ruleIndex].TargetListIDs))
		for _, targetID := range conflictRules[ruleIndex].TargetListIDs {
			source, ok := sourceByID[targetID]
			if ok && !source.PendingDeletion {
				filteredTargets = append(filteredTargets, targetID)
			}
		}
		conflictRules[ruleIndex].TargetListIDs = filteredTargets
	}
	for _, conflict := range RoutingRuleConflicts(conflictRules, targetRules, targetKinds) {
		result.Blockers = append(result.Blockers, PlanIssue{Code: "routing_rule_conflict", Status: "blocker", LogicalID: conflict.RuleAID, EgressID: conflict.EgressA, Reason: conflict.Reason})
	}
	for _, warning := range RoutingRuleSubjectWarnings(conflictRules) {
		result.Warnings = append(result.Warnings, PlanIssue{Code: "routing_subject_overlap_indeterminate", Status: "warning", LogicalID: warning.RuleAID, EgressID: warning.EgressA, Reason: warning.Reason})
	}
	for _, resolution := range DomainProjectionResolutions(conflictRules, targetRules, targetKinds, egressByID) {
		issue := PlanIssue{Code: resolution.Code, Status: resolution.Severity, LogicalID: resolution.RuleAID, EgressID: resolution.EgressA, Reason: resolution.Reason}
		if resolution.Severity == "blocker" {
			result.Blockers = append(result.Blockers, issue)
		} else {
			result.Warnings = append(result.Warnings, issue)
		}
	}

	// Collect confirmed auto-follow member IP resolutions across all unified rules.
	result.AccessResolutions = append(result.AccessResolutions, collectUnifiedMemberResolutions(sortedRules, terminals)...)

	// Determine the single canonical owner egress for each referenced target list:
	// the highest-priority active egress rule referencing it wins (providing clean
	// DNS resolution and shared address-list ownership), falling back to an
	// inactive egress rule, or sharedTargetOwnerEgressID for block/direct-only targets.
	activeOwnerByTarget := make(map[string]string)
	fallbackOwnerByTarget := make(map[string]string)
	referencedEgresses := make(map[string]bool)
	needsLocalExclusion := false
	needsAutoInternetWANBlock := false
	hasCustomInternetBlock := false
	for _, rule := range sortedRules {
		if _, scheduleErr := trafficRuleScheduleMatchers(rule); scheduleErr != nil {
			if rule.Enabled {
				result.Blockers = append(result.Blockers, PlanIssue{Code: "invalid_rule_schedule", Status: "blocker", LogicalID: rule.ID, EgressID: rule.EgressID, Reason: scheduleErr.Error()})
			}
		}
		if rule.IsInternetTarget() && rule.Enabled {
			needsLocalExclusion = true
			if rule.IsBlock() {
				if rule.HasCustomInternetInterfaces() {
					hasCustomInternetBlock = true
				} else {
					needsAutoInternetWANBlock = true
				}
			}
		}
		if rule.UsesEgress() {
			egress, ok := egressByID[rule.EgressID]
			if !ok || egress.PendingDeletion {
				if rule.Enabled {
					result.Blockers = append(result.Blockers, PlanIssue{Code: "routing_rule_egress_unavailable", Status: "blocker", LogicalID: rule.ID, EgressID: rule.EgressID, Reason: "规则「" + displayName(rule.Name, rule.ID) + "」引用的出口不存在或正在清理：" + rule.EgressID})
				}
				continue
			}
			referencedEgresses[egress.ID] = true
			if !rule.IsInternetTarget() {
				for _, targetID := range rule.TargetListIDs {
					if rule.Enabled && egress.Enabled {
						if activeOwnerByTarget[targetID] == "" {
							activeOwnerByTarget[targetID] = egress.ID
						}
					} else if fallbackOwnerByTarget[targetID] == "" {
						fallbackOwnerByTarget[targetID] = egress.ID
					}
				}
			}
		}
	}

	ownerForTarget := func(targetID string) string {
		if id := activeOwnerByTarget[targetID]; id != "" {
			return id
		}
		if id := fallbackOwnerByTarget[targetID]; id != "" {
			return id
		}
		return sharedTargetOwnerEgressID
	}

	projectionPriorities := DomainProjectionPriorities(sortedRules, targetKinds, egressByID)
	routingDNSStatics := make([]routingDNSStaticEntry, 0)
	sharedTargets := make(map[string]*routingTargetProjection)
	byOwner := make(map[string]map[string]*routingTargetProjection)

	for _, rule := range sortedRules {
		if rule.IsInternetTarget() {
			continue
		}
		egressEnabled := true
		if rule.UsesEgress() {
			egress, ok := egressByID[rule.EgressID]
			if !ok || egress.PendingDeletion {
				continue
			}
			egressEnabled = egress.Enabled
		}
		materializedTargets := 0
		effectiveTargets := 0
		for _, targetID := range rule.TargetListIDs {
			source, sourceOK := sourceByID[targetID]
			if !sourceOK || source.PendingDeletion {
				if rule.Enabled {
					result.Blockers = append(result.Blockers, PlanIssue{Code: "routing_rule_target_unavailable", Status: "blocker", LogicalID: rule.ID, EgressID: rule.EgressID, Reason: "规则「" + displayName(rule.Name, rule.ID) + "」引用的目标列表不存在或正在清理：" + targetID})
				}
				continue
			}
			if targetVersionForPlan(source, targetScope) == "" {
				result.Warnings = append(result.Warnings, PlanIssue{Code: "target_list_has_no_version", Status: "warning", LogicalID: rule.ID, EgressID: rule.EgressID, Reason: "目标列表尚无可应用版本：" + source.Name})
				continue
			}
			materializedTargets++
			plainRules := domainPlainRules(targetRules[targetID])
			keywordRules := domainKeywordRules(targetRules[targetID])
			if source.Kind != KindDomain || len(plainRules) > 0 || rule.IncludeKeywordDomains && len(keywordRules) > 0 {
				effectiveTargets++
			}
			ownerID := ownerForTarget(targetID)
			projection := sharedTargets[targetID]
			if projection == nil {
				projection = &routingTargetProjection{
					id: targetID, source: source, rules: targetRules[targetID],
					plainRules:  plainRules,
					list:        RoutingTargetListNameForSource(managerID, deviceID, ownerID, source),
					keywordList: RoutingKeywordTargetListName(managerID, deviceID, ownerID, source.ID),
				}
				sharedTargets[targetID] = projection
				if byOwner[ownerID] == nil {
					byOwner[ownerID] = make(map[string]*routingTargetProjection)
				}
				byOwner[ownerID][targetID] = projection
			}
			if source.Kind == KindDomain && rule.IncludeKeywordDomains {
				projection.keywordRules = keywordRules
			}
			ruleEffectivelyActive := rule.Enabled && egressEnabled
			if source.Kind != KindDomain || len(plainRules) > 0 {
				projection.plainActive = projection.plainActive || ruleEffectivelyActive
			}
			if source.Kind == KindDomain && len(keywordRules) > 0 && rule.IncludeKeywordDomains {
				projection.keywordActive = projection.keywordActive || ruleEffectivelyActive
				if ruleEffectivelyActive {
					if !projection.keywordPriorityActive || rule.Priority < projection.keywordPriority || rule.Priority == projection.keywordPriority && rule.ID < projection.keywordRuleID {
						projection.keywordPriority, projection.keywordRuleID = rule.Priority, rule.ID
					}
					projection.keywordPriorityActive = true
					projection.keywordPrioritySet = true
				} else if !projection.keywordPriorityActive && (!projection.keywordPrioritySet || rule.Priority < projection.keywordPriority || rule.Priority == projection.keywordPriority && rule.ID < projection.keywordRuleID) {
					projection.keywordPriority, projection.keywordRuleID = rule.Priority, rule.ID
					projection.keywordPrioritySet = true
				}
			}
			projection.active = projection.plainActive || projection.keywordActive
		}
		if rule.Enabled && materializedTargets > 0 && effectiveTargets == 0 {
			result.Blockers = append(result.Blockers, PlanIssue{
				Code: "routing_target_empty_after_keyword_filter", Status: "blocker", LogicalID: rule.ID, EgressID: rule.EgressID,
				Reason: "规则「" + displayName(rule.Name, rule.ID) + "」启用后所有目标列表都只包含被关闭的 DOMAIN-KEYWORD 规则，无法生成有效目标；请开启「启用关键字域名规则」或选择包含普通域名/IP规则的目标列表",
			})
		}
	}

	// Materialize local/private exclusion address lists when any enabled rule
	// targets "internet".
	localListByFamily := map[AddressFamily]string{}
	if needsLocalExclusion {
		for _, family := range []AddressFamily{FamilyIPv4, FamilyIPv6} {
			lanPrefixes, _ := scope.PrefixesForFamily(string(family))
			exclusions := LocalExclusionPrefixes(family, lanPrefixes)
			listName := TrafficLocalListName(managerID, deviceID, family)
			localListByFamily[family] = listName
			menu := routeros.MenuIPFirewallAddressList
			if family == FamilyIPv6 {
				menu = routeros.MenuIPv6FirewallAddressList
			}
			for _, prefix := range exclusions {
				add("traffic-local:"+string(family)+":"+prefix, menu, "foundation", "本地与私网排除范围 · "+routingFamilyLabel(string(family)), map[string]string{
					"list": listName, "address": prefix, "disabled": "no",
				})
			}
		}
	}

	// Discover RouterOS WAN default-route interfaces when any enabled auto-mode
	// rule blocks "internet", and validate custom per-rule blocked egress
	// interfaces when specified.
	internetWANs := map[string][]string{}
	internetWANIssues := map[string]string{}
	if needsAutoInternetWANBlock {
		discovery := discoverInternetEgressesDetailed(ctx, reader, scope)
		internetWANs, internetWANIssues = discovery.Egresses, discovery.Issues
		result.InternetEgressCandidates = discovery.Candidates
		if selectedInternetEgresses != nil {
			internetWANs, internetWANIssues = selectInternetEgresses(discovery, selectedInternetEgresses)
		}
		for _, family := range []AddressFamily{FamilyIPv4, FamilyIPv6} {
			egressNames := internetWANs[string(family)]
			if len(egressNames) > 1 {
				listName := TrafficInternetEgressListName(managerID, deviceID, family)
				add("traffic-internet-egress:list:"+string(family), routeros.MenuInterfaceList, "foundation", "流量规则互联网出口接口列表 · "+routingFamilyLabel(string(family)), map[string]string{"name": listName})
				for _, iface := range egressNames {
					add("traffic-internet-egress:member:"+string(family)+":"+iface, routeros.MenuInterfaceListMember, "foundation", "流量规则互联网出口接口 "+cleanReadableLabel(iface), map[string]string{"list": listName, "interface": iface})
				}
			}
		}
	}
	customRuleEgresses := map[string][]string{}
	if hasCustomInternetBlock {
		var ifaceByName map[string]routeros.RouterOSObject
		if reader != nil {
			if rawIfaces, err := reader.PolicyList(ctx, routeros.ReadMenuInterface, []string{"name", "type", "disabled"}); err == nil && len(rawIfaces) > 0 {
				ifaceByName = make(map[string]routeros.RouterOSObject, len(rawIfaces))
				for _, obj := range rawIfaces {
					if name := strings.TrimSpace(obj["name"]); name != "" {
						ifaceByName[name] = obj
					}
				}
			}
		}
		for _, rule := range sortedRules {
			if !rule.Enabled || !rule.HasCustomInternetInterfaces() {
				continue
			}
			valid := make([]string, 0, len(rule.InternetInterfaces))
			invalid := make([]string, 0)
			for _, iface := range rule.InternetInterfaces {
				if ifaceByName != nil {
					obj, found := ifaceByName[iface]
					if !found || routerBool(obj["disabled"], false) {
						invalid = append(invalid, iface)
						continue
					}
				}
				valid = append(valid, iface)
			}
			if len(invalid) > 0 {
				result.Blockers = append(result.Blockers, PlanIssue{
					Code:      "traffic_rule_internet_interface_unavailable",
					Status:    "blocker",
					LogicalID: rule.ID,
					Reason:    "规则「" + displayName(rule.Name, rule.ID) + "」指定的阻断出口接口在 RouterOS 上不存在或已禁用：" + strings.Join(invalid, "、"),
				})
				continue
			}
			if len(valid) == 0 {
				continue
			}
			customRuleEgresses[rule.ID] = valid
			if len(valid) > 1 {
				listName := TrafficRuleInternetEgressListName(managerID, deviceID, rule.ID)
				ruleLabel := cleanReadableLabel(displayName(rule.Name, rule.ID))
				add("traffic-rule-egress:list:"+rule.ID, routeros.MenuInterfaceList, "foundation", "流量阻断指定出口列表 · "+ruleLabel, map[string]string{"name": listName})
				for _, iface := range valid {
					add("traffic-rule-egress:member:"+rule.ID+":"+iface, routeros.MenuInterfaceListMember, "foundation", "流量阻断指定出口 · "+ruleLabel+" · "+cleanReadableLabel(iface), map[string]string{"list": listName, "interface": iface})
				}
			}
		}
	}

	// Emit egress foundations (route tables, routes, DNS forwarders/transport,
	// and IP/domain target projections owned by each referenced egress).
	egressTables := make(map[string]map[AddressFamily]string)
	for _, egress := range egresses {
		if egress.PendingDeletion || !referencedEgresses[egress.ID] {
			continue
		}
		families := enabledFamilies(egress.Families)
		if len(families) == 0 {
			result.Blockers = append(result.Blockers, issue("family_required", "", egress.ID, "至少启用一个地址族"))
			continue
		}
		disabled := "no"
		if !egress.Enabled {
			disabled = "yes"
		}
		strategyLabel := "策略 " + cleanReadableLabel(egress.Name)
		targets := sortedRoutingTargets(byOwner[egress.ID])
		targetByList := make(map[string]*routingTargetProjection, len(targets))
		for _, target := range targets {
			targetByList[target.list] = target
			if target.keywordList != "" {
				targetByList[target.keywordList] = target
			}
		}
		addEgress := func(logicalID string, menu routeros.MutationMenu, phase string, fields map[string]string) {
			target := targetByList[firstNonEmptyString(fields["list"], fields["dst-address-list"], fields["address-list"])]
			label := routingObjectCommentLabel(logicalID, strategyLabel, target)
			add(logicalID, menu, phase, label, fields)
		}
		domainTargets := make([]*routingTargetProjection, 0)
		for _, target := range targets {
			if target.source.Kind == KindDomain {
				domainTargets = append(domainTargets, target)
			}
		}
		if len(domainTargets) > 0 {
			buildRoutingDomainObjects(result, addEgress, egress, families, domainTargets, disabled, managerID, deviceID, projectionPriorities, &routingDNSStatics)
		}
		for _, target := range targets {
			if target.source.Kind != KindIP {
				continue
			}
			listDisabled := "yes"
			if target.active {
				listDisabled = "no"
			}
			for _, targetRule := range target.rules {
				family := ipRuleFamily(targetRule.RuleType)
				if family == "" {
					continue
				}
				menu := routeros.MenuIPFirewallAddressList
				if family == FamilyIPv6 {
					menu = routeros.MenuIPv6FirewallAddressList
				}
				logicalID := "routing-target-addr:" + egress.ID + ":" + target.id + ":" + targetRule.RuleType + ":" + targetRule.Domain
				addEgress(logicalID, menu, "foundation", map[string]string{"list": target.list, "address": targetRule.Domain, "disabled": listDisabled})
			}
		}

		egressTables[egress.ID] = make(map[AddressFamily]string)
		for _, family := range families {
			gateway := strings.TrimSpace(family.Gateway)
			if gateway == "" && family.WANSource != "next-hop" {
				resolution, resolveErr := ResolveGateway(ctx, reader, family)
				if resolveErr != nil {
					result.Blockers = append(result.Blockers, issue("gateway_discovery_failed", string(family.Family), egress.ID, "无法读取该出口的下一跳网关："+resolveErr.Error()))
					continue
				}
				if resolution.PointToPoint {
					gateway = strings.TrimSpace(family.WANInterface)
				} else if resolution.Gateway != "" {
					gateway = resolution.Gateway
				} else if len(resolution.Candidates) > 1 {
					result.Blockers = append(result.Blockers, issue("gateway_ambiguous", string(family.Family), egress.ID, "该出口发现了多个可能的下一跳网关，请手动选择"))
					continue
				} else {
					result.Blockers = append(result.Blockers, issue("gateway_required", string(family.Family), egress.ID, "普通出口接口未发现明确下一跳网关，请手动填写网关 IP"))
					continue
				}
			}
			table, ok := buildRoutingFamilyFoundation(result, addEgress, egress, family, gateway, managerID, deviceID, disabled)
			if !ok {
				continue
			}
			egressTables[egress.ID][family.Family] = table
		}
	}

	// Emit shared targets owned solely by block/direct rules (not referenced by
	// any egress rule).
	if sharedOwned := sortedRoutingTargets(byOwner[sharedTargetOwnerEgressID]); len(sharedOwned) > 0 {
		buildSharedDefaultTargets(ctx, result, add, reader, sharedOwned, projectionPriorities, &routingDNSStatics, managerID, deviceID)
	}

	// Compile source matchers once per rule & family so mangle and filter guard
	// chains share the exact same subject address-lists and warnings.
	matchersByFamily := map[AddressFamily]map[string]routingSourceMatcher{
		FamilyIPv4: {},
		FamilyIPv6: {},
	}
	for _, rule := range sortedRules {
		if rule.UsesEgress() {
			if egress, ok := egressByID[rule.EgressID]; !ok || egress.PendingDeletion {
				continue
			}
		}
		ruleEnabled := rule.Enabled
		if rule.UsesEgress() {
			ruleEnabled = ruleEnabled && egressByID[rule.EgressID].Enabled
		}
		// Skip compiling source matchers for disabled direct/block rules so
		// inactive rules never leave unneeded address-lists on RouterOS.
		if !rule.UsesEgress() && !ruleEnabled {
			continue
		}
		matchedAnyFamily := false
		for _, family := range []AddressFamily{FamilyIPv4, FamilyIPv6} {
			if !rule.IsInternetTarget() && len(unifiedRuleTargetsForFamily(rule, sharedTargets, family)) == 0 {
				continue
			}
			addRule := func(logicalID string, menu routeros.MutationMenu, phase string, fields map[string]string) {
				label := "流量规则来源 · " + cleanReadableLabel(displayName(rule.Name, rule.ID)) + " · " + routingFamilyLabel(string(family))
				add(logicalID, menu, phase, label, fields)
			}
			matcher, ok := compileUnifiedSourceMatcher(result, addRule, rule, family, scope, ingressLists, ingressReady, terminals, ruleEnabled, managerID, deviceID)
			if ok {
				matchersByFamily[family][rule.ID] = matcher
				matchedAnyFamily = true
			}
		}
		if rule.Enabled && rule.SourceScope != nil && rule.SourceScope.Kind == RoutingSourceAll && !matchedAnyFamily {
			result.Blockers = append(result.Blockers, PlanIssue{
				Code: "access_subject_scope_unavailable", Status: "blocker", LogicalID: rule.ID, EgressID: rule.EgressID,
				Reason: "规则「" + displayName(rule.Name, rule.ID) + "」选择了「全部内网客户端」，但当前没有可证明的本地可信网络范围，请检查路由器 LAN 配置或改用指定接口/IP",
			})
		}
	}

	// Compile unified mangle prerouting + mark-routing + disabled-family drops
	// + RouterOutput + filter forward guard chain for each address family.
	for _, family := range []AddressFamily{FamilyIPv4, FamilyIPv6} {
		buildUnifiedMangleFamily(
			result, add, family, sortedRules, egresses, egressByID, egressTables,
			sharedTargets, matchersByFamily[family], localListByFamily[family],
			managerID, deviceID,
		)
		buildTrafficGuardFamily(
			result, add, family, sortedRules, egressByID, sharedTargets,
			matchersByFamily[family], localListByFamily[family],
			internetWANs[string(family)], internetWANIssues[string(family)],
			customRuleEgresses,
			managerID, deviceID,
		)
	}

	reorderRoutingConnectionObjects(result)
	sortRoutingDNSStaticEntries(routingDNSStatics)
	routingDNSStatics = dedupeRoutingDNSStaticEntries(result, routingDNSStatics)
	for _, entry := range routingDNSStatics {
		add(entry.logicalID, routeros.MenuIPDNSStatic, "dns", entry.label, entry.fields)
	}
	return nil
}

func buildSharedDefaultTargets(
	ctx context.Context,
	result *DesiredResult,
	add func(string, routeros.MutationMenu, string, string, map[string]string),
	reader PolicyReader,
	targets []*routingTargetProjection,
	projectionPriorities map[string]int,
	dnsStatics *[]routingDNSStaticEntry,
	managerID, deviceID string,
) {
	domainTargets := make([]*routingTargetProjection, 0)
	for _, target := range targets {
		if target.source.Kind == KindDomain && target.active {
			domainTargets = append(domainTargets, target)
			continue
		}
		if target.source.Kind != KindIP || !target.active {
			continue
		}
		for _, targetRule := range target.rules {
			family := ipRuleFamily(targetRule.RuleType)
			if family == "" {
				continue
			}
			menu := routeros.MenuIPFirewallAddressList
			if family == FamilyIPv6 {
				menu = routeros.MenuIPv6FirewallAddressList
			}
			logicalID := "routing-target-addr:" + sharedTargetOwnerEgressID + ":" + target.id + ":" + targetRule.RuleType + ":" + targetRule.Domain
			add(logicalID, menu, "foundation", "流量规则目标地址 · "+routingTargetNameLabel(target.source.Name)+" IP", map[string]string{
				"list": target.list, "address": targetRule.Domain, "disabled": "no",
			})
		}
	}
	if len(domainTargets) == 0 {
		return
	}
	upstream, upstreamErr := accessDNSUpstream(ctx, reader)
	if upstreamErr != nil {
		result.Blockers = append(result.Blockers, PlanIssue{Code: "access_dns_upstream_unavailable", Status: "blocker", Reason: upstreamErr.Error()})
		return
	}
	forwarder := TrafficDefaultForwarderName(managerID, deviceID)
	add("traffic-default-forwarder", routeros.MenuIPDNSForwarders, "dns", "流量规则默认 DNS 转发器", map[string]string{
		"name": forwarder, "dns-servers": upstream, "disabled": "no",
	})
	for _, target := range domainTargets {
		plainPriority, ok := projectionPriorities[sharedTargetOwnerEgressID+"\x00"+target.id]
		if !ok {
			plainPriority = projectionPriorityUnset
		}
		plainDisabled := routerBoolValue(!target.plainActive)
		keywordDisabled := routerBoolValue(!target.keywordActive)
		for _, targetRule := range projectionPlainRules(target) {
			matchSubdomain := "no"
			if targetRule.RuleType == "DOMAIN-SUFFIX" {
				matchSubdomain = "yes"
			}
			logicalID := "routing-dns:" + sharedTargetOwnerEgressID + ":" + target.id + ":" + targetRule.RuleType + ":" + targetRule.Domain
			fields := map[string]string{
				"name": targetRule.Domain, "type": "FWD", "forward-to": forwarder,
				"address-list": target.list, "disabled": plainDisabled, "match-subdomain": matchSubdomain,
			}
			*dnsStatics = append(*dnsStatics, routingDNSStaticEntry{
				priority: plainPriority, egressID: sharedTargetOwnerEgressID, targetID: target.id,
				ruleType: targetRule.RuleType, domain: targetRule.Domain,
				logicalID: logicalID, label: "流量规则目标 DNS · " + routingTargetNameLabel(target.source.Name),
				fields: fields, egressName: "默认 DNS", targetName: displayName(target.source.Name, target.id),
			})
		}
		keywordRules := projectionKeywordRules(target)
		if target.keywordList == "" || len(keywordRules) == 0 {
			continue
		}
		for _, keyword := range keywordRules {
			logicalID := "routing-dns:" + sharedTargetOwnerEgressID + ":" + target.id + ":" + keyword.RuleType + ":" + keyword.Domain
			fields := map[string]string{
				"regexp": routerOSDNSKeywordRegexp(keyword.Domain), "type": "FWD",
				"forward-to": forwarder, "address-list": target.keywordList, "disabled": keywordDisabled,
			}
			*dnsStatics = append(*dnsStatics, routingDNSStaticEntry{
				priority: target.keywordPriority, ruleID: target.keywordRuleID, keyword: true,
				egressID: sharedTargetOwnerEgressID, targetID: target.id, ruleType: keyword.RuleType, domain: keyword.Domain,
				logicalID: logicalID, label: "流量规则目标 DNS · " + routingTargetNameLabel(target.source.Name),
				fields: fields, egressName: "默认 DNS", targetName: displayName(target.source.Name, target.id),
			})
		}
	}
}

func collectUnifiedMemberResolutions(rules []RoutingRule, terminals []accesscontrol.Terminal) []accesscontrol.MemberResolution {
	resolutions := make([]accesscontrol.MemberResolution, 0)
	for _, rule := range rules {
		members := RoutingRuleMembers(rule)
		if len(members) == 0 {
			continue
		}
		evaluations := accesscontrol.EvaluateMembers(members, terminals)
		for _, evaluation := range evaluations {
			projectionChanged := !sameStringSlice(evaluation.IPv4, evaluation.Member.LastIPv4) || !sameStringSlice(evaluation.IPv6, evaluation.Member.LastIPv6)
			if evaluation.Member.Binding == accesscontrol.BindingAuto && accesscontrol.IsReliableMAC(evaluation.Member.AnchorMAC) && projectionChanged &&
				(evaluation.State == accesscontrol.MemberResolved || evaluation.IdentityChanged || len(evaluation.RemovedIPv4)+len(evaluation.RemovedIPv6) > 0) {
				resolutions = append(resolutions, accesscontrol.MemberResolution{
					RuleID: rule.ID, TerminalID: evaluation.Member.TerminalID, AnchorMAC: evaluation.Member.AnchorMAC,
					IPv4: append([]string{}, evaluation.IPv4...), IPv6: append([]string{}, evaluation.IPv6...),
				})
			}
		}
	}
	return resolutions
}

func sameStringSlice(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func compileUnifiedSourceMatcher(
	result *DesiredResult,
	add func(string, routeros.MutationMenu, string, map[string]string),
	rule RoutingRule,
	family AddressFamily,
	scope accesscontrol.Scope,
	ingressLists map[string]string,
	ingressReady map[string]bool,
	terminals []accesscontrol.Terminal,
	enabled bool,
	managerID, deviceID string,
) (routingSourceMatcher, bool) {
	if rule.SourceScope != nil && rule.SourceScope.Kind == RoutingSourceAll {
		lanPrefixes, trusted := scope.PrefixesForFamily(string(family))
		if !trusted {
			if rule.Enabled {
				result.Warnings = append(result.Warnings, PlanIssue{
					Code: "routing_subject_scope_unavailable", Status: "warning", Family: string(family), LogicalID: rule.ID, EgressID: rule.EgressID,
					Reason: "没有可证明的 " + routingFamilyLabel(string(family)) + " 本地可信网络范围，本规则该地址族暂不生效",
				})
			}
			return routingSourceMatcher{}, false
		}
		addresses := lanPrefixes
		if len(rule.SourceScope.ExcludePrefixes) > 0 {
			addresses = SubtractPrefixes(lanPrefixes, rule.SourceScope.ExcludePrefixes, family)
			if len(addresses) == 0 {
				if rule.Enabled {
					result.Warnings = append(result.Warnings, PlanIssue{
						Code: "routing_subject_excluded_empty", Status: "warning", Family: string(family), LogicalID: rule.ID, EgressID: rule.EgressID,
						Reason: "排除地址覆盖了全部 " + routingFamilyLabel(string(family)) + " 本地网段，本规则该地址族暂不生效",
					})
				}
				return routingSourceMatcher{}, false
			}
		}
		listName := RoutingSubjectListName(managerID, deviceID, rule.ID, family)
		materializeRoutingSubjectList(add, rule, family, listName, enabled, addresses)
		return routingSourceMatcher{boundary: "selected", subjectList: listName}, true
	}
	return compileRoutingSourceMatcher(result, add, rule, EgressFamily{Family: family}, ingressLists, ingressReady, terminals, enabled, managerID, deviceID)
}

func buildUnifiedMangleFamily(
	result *DesiredResult,
	add func(string, routeros.MutationMenu, string, string, map[string]string),
	family AddressFamily,
	sortedRules []RoutingRule,
	egresses []Egress,
	egressByID map[string]Egress,
	egressTables map[string]map[AddressFamily]string,
	sharedTargets map[string]*routingTargetProjection,
	matchersByRule map[string]routingSourceMatcher,
	localListName string,
	managerID, deviceID string,
) {
	familyName := string(family)
	mangleMenu, filterMenu := routeros.MenuIPFirewallMangle, routeros.MenuIPFirewallFilter
	if family == FamilyIPv6 {
		mangleMenu, filterMenu = routeros.MenuIPv6FirewallMangle, routeros.MenuIPv6FirewallFilter
	}

	// Precompute whether any lower-priority enabled egress rule exists after
	// each rule index (used to protect block+internet rules against side-router
	// egresses below them).
	hasLowerEgress := make([]bool, len(sortedRules))
	seenLower := false
	for index := len(sortedRules) - 1; index >= 0; index-- {
		hasLowerEgress[index] = seenLower
		r := sortedRules[index]
		if r.Enabled && r.UsesEgress() {
			if eg, ok := egressByID[r.EgressID]; ok && !eg.PendingDeletion && eg.Enabled {
				seenLower = true
			}
		}
	}

	type groupEntry struct {
		egress Egress
		table  string
		block  bool
		group  routingExecutionGroup
	}
	executionGroups := make(map[string]groupEntry)
	disabledFamilyWarned := make(map[string]bool)
	usedRouterTargetsByEgress := make(map[string]map[string]bool)
	routerInternetByEgress := make(map[string]bool)

	for index, rule := range sortedRules {
		matcher, hasMatcher := matchersByRule[rule.ID]
		if !hasMatcher {
			continue
		}
		timeMatchers, scheduleErr := trafficRuleScheduleMatchers(rule)
		if scheduleErr != nil {
			continue
		}
		ruleLabel := cleanReadableLabel(displayName(rule.Name, rule.ID))

		switch rule.EffectiveAction() {
		case RuleActionDirect:
			if !rule.Enabled {
				continue
			}
			if rule.IsInternetTarget() {
				if localListName == "" {
					continue
				}
				for windowIndex, timeMatcher := range timeMatchers {
					suffix := trafficScheduleSuffix(timeMatcher, windowIndex)
					fields := map[string]string{
						"chain": "prerouting", "dst-address-type": "!local",
						"connection-state": "new", "connection-mark": "no-mark",
						"dst-address-list": "!" + localListName,
						"action": "accept", "disabled": "no",
					}
					applyMangleSourceMatcher(fields, matcher)
					if timeMatcher != "" {
						fields["time"] = timeMatcher
					}
					logicalID := "routing-rule-direct:" + rule.ID + ":" + familyName + ":internet" + suffix
					add(logicalID, mangleMenu, "activation", "默认路由直连放行 · "+ruleLabel+" · 整个互联网", fields)
					recordRoutingConnectionOrder(result, logicalID, rule)
				}
				continue
			}
			for _, target := range unifiedRuleTargetsForFamily(rule, sharedTargets, family) {
				for _, targetList := range routingTargetListsForRule(target, rule) {
					kwSuffix := ""
					if targetList == target.keywordList {
						kwSuffix = ":keyword"
					}
					for windowIndex, timeMatcher := range timeMatchers {
						suffix := trafficScheduleSuffix(timeMatcher, windowIndex)
						fields := map[string]string{
							"chain": "prerouting", "dst-address-type": "!local",
							"connection-state": "new", "connection-mark": "no-mark",
							"dst-address-list": targetList,
							"action": "accept", "disabled": "no",
						}
						applyMangleSourceMatcher(fields, matcher)
						if timeMatcher != "" {
							fields["time"] = timeMatcher
						}
						logicalID := "routing-rule-direct:" + rule.ID + ":" + familyName + ":" + target.id + kwSuffix + suffix
						add(logicalID, mangleMenu, "activation", "默认路由直连放行 · "+ruleLabel+" · "+routingTargetNameLabel(target.source.Name), fields)
						recordRoutingConnectionOrder(result, logicalID, rule)
					}
				}
			}

		case RuleActionBlock:
			if !rule.Enabled {
				continue
			}
			// If an auto-mode block+internet rule sits above a lower-priority
			// egress rule, stop prerouting from diverting blocked internet traffic
			// to a LAN side-router next-hop. When custom InternetInterfaces are
			// selected (e.g. block pppoe-out1 only, allow wg0), lower egress rules
			// targeting unblocked interfaces remain allowed.
			if rule.IsInternetTarget() && !rule.HasCustomInternetInterfaces() && hasLowerEgress[index] && localListName != "" {
				for windowIndex, timeMatcher := range timeMatchers {
					suffix := trafficScheduleSuffix(timeMatcher, windowIndex)
					fields := map[string]string{
						"chain": "prerouting", "dst-address-type": "!local",
						"connection-state": "new", "connection-mark": "no-mark",
						"dst-address-list": "!" + localListName,
						"action": "accept", "disabled": "no",
					}
					applyMangleSourceMatcher(fields, matcher)
					if timeMatcher != "" {
						fields["time"] = timeMatcher
					}
					logicalID := "routing-rule-block-guard:" + rule.ID + ":" + familyName + ":internet" + suffix
					add(logicalID, mangleMenu, "activation", "阻断防绕过保护 · "+ruleLabel+" · 整个互联网", fields)
					recordRoutingConnectionOrder(result, logicalID, rule)
				}
			}

		case RuleActionEgress:
			egress, ok := egressByID[rule.EgressID]
			if !ok || egress.PendingDeletion {
				continue
			}
			table := egressTables[egress.ID][family]
			block := table == ""
			var familyConfig EgressFamily
			familyConfig.Family = family
			for _, candidate := range egress.Families {
				if candidate.Family == family {
					familyConfig = candidate
					break
				}
			}

			type dstSpec struct {
				list      string
				logicalID string
				target    *routingTargetProjection
			}
			dstSpecs := make([]dstSpec, 0)
			if rule.IsInternetTarget() {
				if localListName == "" {
					continue
				}
				dstSpecs = append(dstSpecs, dstSpec{
					list:      "!" + localListName,
					logicalID: "routing-rule-connection:" + rule.ID + ":" + familyName + ":internet",
				})
				if rule.Enabled {
					routerInternetByEgress[egress.ID] = true
				}
			} else {
				ruleTargets := unifiedRuleTargetsForFamily(rule, sharedTargets, family)
				if len(ruleTargets) == 0 {
					continue
				}
				for _, target := range ruleTargets {
					for _, targetList := range routingTargetListsForRule(target, rule) {
						lid := "routing-rule-connection:" + rule.ID + ":" + familyName + ":" + target.id
						if targetList == target.keywordList {
							lid += ":keyword"
						}
						dstSpecs = append(dstSpecs, dstSpec{list: targetList, logicalID: lid, target: target})
					}
					if rule.Enabled {
						if usedRouterTargetsByEgress[egress.ID] == nil {
							usedRouterTargetsByEgress[egress.ID] = make(map[string]bool)
						}
						usedRouterTargetsByEgress[egress.ID][target.id] = true
					}
				}
			}
			if len(dstSpecs) == 0 {
				continue
			}

			disabled := "no"
			if !egress.Enabled || !rule.Enabled {
				disabled = "yes"
			}
			effectiveEnabled := egress.Enabled && rule.Enabled
			groupKey := routingExecutionGroupKey(egress, familyConfig, table, matcher.boundary, rule, matcher.subjectList, matcher.ingressList, effectiveEnabled)
			entry, exists := executionGroups[groupKey]
			if !exists {
				logicalID := "routing-rule-routing:" + egress.ID + ":" + familyName + ":" + matcher.boundary
				if matcher.boundary != "ingress" {
					logicalID += ":" + rule.ID
				}
				if matcher.boundary == "ingress" || matcher.boundary == "excluded" {
					logicalID += ":" + shortHash("ingress:"+matcher.ingressList, 8)
				}
				executionState := "disabled"
				if effectiveEnabled {
					executionState = "enabled"
				}
				logicalID += ":" + executionState
				markPrefix := "rb_"
				if block {
					markPrefix = "rb_bl_"
					logicalID = strings.Replace(logicalID, "routing-rule-routing:", "routing-rule-block:", 1)
				}
				markKey := "routing-execution-mark:" + groupKey
				if block {
					markKey += "\x00" + managerID + "\x00" + deviceID
				}
				entry = groupEntry{
					egress: egress, table: table, block: block,
					group: routingExecutionGroup{
						boundary: matcher.boundary, subjectList: matcher.subjectList, ingressList: matcher.ingressList,
						inInterface: matcher.inInterface, inInterfaceList: matcher.inInterfaceList,
						mark: markPrefix + shortHash(markKey, 12), logicalID: logicalID, enabled: effectiveEnabled,
					},
				}
				executionGroups[groupKey] = entry
			}
			if block && effectiveEnabled && !disabledFamilyWarned[egress.ID] {
				disabledFamilyWarned[egress.ID] = true
				result.Warnings = append(result.Warnings, PlanIssue{Code: "disabled_family_drops_new_connections", Status: "warning", Family: familyName, EgressID: egress.ID, Reason: "关闭的地址族将阻断匹配策略的新连接，不会回落 main；已建立连接可持续至自然结束。DNS 的 A/AAAA 解析不变。"})
			}
			strategyLabel := "策略 " + cleanReadableLabel(egress.Name)
			for _, spec := range dstSpecs {
				for windowIndex, timeMatcher := range timeMatchers {
					suffix := trafficScheduleSuffix(timeMatcher, windowIndex)
					fields := map[string]string{
						"chain": "prerouting", "dst-address-type": "!local",
						"connection-state": "new", "connection-mark": "no-mark",
						"dst-address-list": spec.list, "action": "mark-connection",
						"new-connection-mark": entry.group.mark, "passthrough": "yes", "disabled": disabled,
					}
					applyMangleSourceMatcher(fields, matcher)
					if timeMatcher != "" {
						fields["time"] = timeMatcher
					}
					logicalID := spec.logicalID + suffix
					label := routingObjectCommentLabel(spec.logicalID, strategyLabel, spec.target)
					if spec.target == nil {
						label = "入口连接标记 · " + strategyLabel + " · 整个互联网"
					}
					add(logicalID, mangleMenu, "activation", label, fields)
					recordRoutingConnectionOrder(result, logicalID, rule)
				}
			}
		}
	}

	// Trailing IPv4 scheduled-block no-FastTrack marks: ensure connections
	// subject to a weekly-scheduled block rule stay off FastTrack before the
	// window opens so rb_tf_guard can cut them immediately on schedule.
	if family == FamilyIPv4 {
		for _, rule := range sortedRules {
			if !rule.Enabled || !rule.IsBlock() || !rule.IsScheduled() {
				continue
			}
			matcher, hasMatcher := matchersByRule[rule.ID]
			if !hasMatcher {
				continue
			}
			mark := TrafficNoFastTrackMark(managerID, deviceID, rule.ID, family)
			ruleLabel := cleanReadableLabel(displayName(rule.Name, rule.ID))
			if rule.IsInternetTarget() {
				if localListName == "" {
					continue
				}
				fields := map[string]string{
					"chain": "prerouting", "dst-address-type": "!local",
					"connection-state": "new", "connection-mark": "no-mark",
					"dst-address-list": "!" + localListName,
					"action": "mark-connection", "new-connection-mark": mark,
					"passthrough": "no", "disabled": "no",
				}
				applyMangleSourceMatcher(fields, matcher)
				add("traffic-sched-nofasttrack:"+rule.ID+":ipv4:internet", mangleMenu, "activation", "定时阻断 FastTrack 排除 · "+ruleLabel, fields)
				continue
			}
			for _, target := range unifiedRuleTargetsForFamily(rule, sharedTargets, family) {
				for _, targetList := range routingTargetListsForRule(target, rule) {
					kwSuffix := ""
					if targetList == target.keywordList {
						kwSuffix = ":keyword"
					}
					fields := map[string]string{
						"chain": "prerouting", "dst-address-type": "!local",
						"connection-state": "new", "connection-mark": "no-mark",
						"dst-address-list": targetList,
						"action": "mark-connection", "new-connection-mark": mark,
						"passthrough": "no", "disabled": "no",
					}
					applyMangleSourceMatcher(fields, matcher)
					add("traffic-sched-nofasttrack:"+rule.ID+":ipv4:"+target.id+kwSuffix, mangleMenu, "activation", "定时阻断 FastTrack 排除 · "+ruleLabel+" · "+routingTargetNameLabel(target.source.Name), fields)
				}
			}
		}
	}

	groupKeys := make([]string, 0, len(executionGroups))
	for key := range executionGroups {
		groupKeys = append(groupKeys, key)
	}
	sort.Strings(groupKeys)
	for _, key := range groupKeys {
		entry := executionGroups[key]
		group := entry.group
		disabled := routerBoolValue(!group.enabled)
		strategyLabel := "策略 " + cleanReadableLabel(entry.egress.Name)
		if entry.block {
			add(group.logicalID, filterMenu, "activation", routingObjectCommentLabel(group.logicalID, strategyLabel, nil), map[string]string{
				"chain": "forward", "connection-mark": group.mark, "action": "drop", "disabled": disabled,
			})
			continue
		}
		fields := map[string]string{
			"chain": "prerouting", "dst-address-type": "!local",
			"connection-mark": group.mark, "action": "mark-routing",
			"new-routing-mark": entry.table, "passthrough": "no", "disabled": disabled,
		}
		if group.boundary == "ingress" {
			fields["in-interface-list"] = group.ingressList
		}
		if group.boundary == "direct-interface" {
			fields["in-interface"] = group.inInterface
		}
		if group.boundary == "direct-interface-list" {
			fields["in-interface-list"] = group.inInterfaceList
		}
		if group.boundary == "selected" {
			fields["src-address-list"] = group.subjectList
		}
		if group.boundary == "excluded" {
			fields["in-interface-list"] = group.ingressList
			fields["src-address-list"] = "!" + group.subjectList
		}
		add(group.logicalID, mangleMenu, "activation", routingObjectCommentLabel(group.logicalID, strategyLabel, nil), fields)
	}

	// Emit RouterOS output-chain routing rules for egresses with RouterOutput=true.
	for _, egress := range egresses {
		if egress.PendingDeletion || !egress.RouterOutput {
			continue
		}
		usedTargets := usedRouterTargetsByEgress[egress.ID]
		useInternet := routerInternetByEgress[egress.ID] && localListName != ""
		activeTargets := make([]*routingTargetProjection, 0, len(usedTargets))
		for targetID := range usedTargets {
			if target := sharedTargets[targetID]; target != nil && routingTargetSupportsFamily(target, family) {
				activeTargets = append(activeTargets, target)
			}
		}
		sort.Slice(activeTargets, func(i, j int) bool { return activeTargets[i].id < activeTargets[j].id })
		if len(activeTargets) == 0 && !useInternet {
			continue
		}
		table := egressTables[egress.ID][family]
		block := table == ""
		egressDisabled := routerBoolValue(!egress.Enabled)
		strategyLabel := "策略 " + cleanReadableLabel(egress.Name)
		markPrefix := "rb_"
		if block {
			markPrefix = "rb_bl_"
		}
		routerKey := "routing-router:" + egress.ID + ":" + familyName
		if block {
			routerKey += "\x00" + managerID + "\x00" + deviceID
		}
		routerMark := markPrefix + shortHash(routerKey, 12)
		if useInternet {
			lid := "routing-router-connection:" + egress.ID + ":" + familyName + ":internet"
			add(lid, mangleMenu, "activation", "路由器连接标记 · "+strategyLabel+" · 整个互联网", map[string]string{
				"chain": "output", "dst-address-type": "!local", "connection-state": "new", "connection-mark": "no-mark",
				"dst-address-list": "!" + localListName, "action": "mark-connection", "new-connection-mark": routerMark, "passthrough": "yes", "disabled": egressDisabled,
			})
		}
		for _, target := range activeTargets {
			for _, targetList := range routingTargetListsForRouterOutput(target) {
				lid := "routing-router-connection:" + egress.ID + ":" + familyName + ":" + target.id
				if targetList == target.keywordList {
					lid += ":keyword"
				}
				add(lid, mangleMenu, "activation", routingObjectCommentLabel(lid, strategyLabel, target), map[string]string{
					"chain": "output", "dst-address-type": "!local", "connection-state": "new", "connection-mark": "no-mark",
					"dst-address-list": targetList, "action": "mark-connection", "new-connection-mark": routerMark, "passthrough": "yes", "disabled": egressDisabled,
				})
			}
		}
		if block {
			lid := "routing-router-block:" + egress.ID + ":" + familyName
			add(lid, filterMenu, "activation", routingObjectCommentLabel(lid, strategyLabel, nil), map[string]string{"chain": "output", "connection-mark": routerMark, "action": "drop", "disabled": egressDisabled})
		} else {
			lid := "routing-router-routing:" + egress.ID + ":" + familyName
			add(lid, mangleMenu, "activation", routingObjectCommentLabel(lid, strategyLabel, nil), map[string]string{"chain": "output", "connection-mark": routerMark, "action": "mark-routing", "new-routing-mark": table, "passthrough": "no", "disabled": egressDisabled})
		}
	}
}

func sortRoutingDNSStaticEntries(entries []routingDNSStaticEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		left, right := entries[i], entries[j]
		if left.keyword != right.keyword {
			return left.keyword
		}
		if left.priority != right.priority {
			return left.priority < right.priority
		}
		if left.keyword {
			if left.ruleID != right.ruleID {
				return left.ruleID < right.ruleID
			}
			if left.targetID != right.targetID {
				return left.targetID < right.targetID
			}
			if left.domain != right.domain {
				return left.domain < right.domain
			}
			return left.logicalID < right.logicalID
		}
		if left.egressID != right.egressID {
			return left.egressID < right.egressID
		}
		if left.targetID != right.targetID {
			return left.targetID < right.targetID
		}
		if left.ruleType != right.ruleType {
			return left.ruleType < right.ruleType
		}
		if left.domain != right.domain {
			return left.domain < right.domain
		}
		return left.logicalID < right.logicalID
	})
}

// dedupeRoutingDNSStaticEntries merges deferred DNS Static entries whose
// RouterOS identity collides. RouterOS rejects enabling a second DNS Static
// entry with the same name, type, forward-to and regexp as an already enabled
// one ("failure: entry already exists") even when their address-list,
// match-subdomain or comment differ, so two target lists of the same egress
// that both contain a domain cannot both be projected. Entries are assumed to
// be sorted by sortRoutingDNSStaticEntries; the first entry per identity wins,
// except that a disabled projection always loses to an enabled one from an
// active consumer, and an exact name loses to a suffix, which also covers it.
// Merging two target lists emits one warning naming both.
func dedupeRoutingDNSStaticEntries(result *DesiredResult, entries []routingDNSStaticEntry) []routingDNSStaticEntry {
	if len(entries) == 0 {
		return entries
	}
	kept := make([]routingDNSStaticEntry, 0, len(entries))
	indexByIdentity := make(map[string]int, len(entries))
	type mergeKey struct {
		egressID string
		winner   string
		loser    string
	}
	domainsByMerge := make(map[mergeKey][]string)
	for _, entry := range entries {
		identity := dnsStaticIdentityKey(entry.fields)
		index, seen := indexByIdentity[identity]
		if !seen {
			indexByIdentity[identity] = len(kept)
			kept = append(kept, entry)
			continue
		}
		winner, loser := kept[index], entry
		if winner.fields["disabled"] == "yes" && loser.fields["disabled"] == "no" ||
			winner.fields["disabled"] == loser.fields["disabled"] && winner.fields["match-subdomain"] == "no" && loser.fields["match-subdomain"] == "yes" {
			winner, loser = loser, winner
			kept[index] = winner
		}
		if winner.targetID == loser.targetID {
			continue
		}
		key := mergeKey{egressID: winner.egressID, winner: winner.targetID, loser: loser.targetID}
		domainsByMerge[key] = append(domainsByMerge[key], loser.domain)
	}
	if len(domainsByMerge) == 0 {
		return kept
	}
	keys := make([]mergeKey, 0, len(domainsByMerge))
	for key := range domainsByMerge {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		left, right := keys[i], keys[j]
		if left.egressID != right.egressID {
			return left.egressID < right.egressID
		}
		if left.winner != right.winner {
			return left.winner < right.winner
		}
		return left.loser < right.loser
	})
	egressNameByID := make(map[string]string, len(entries))
	targetNameByID := make(map[string]string, len(entries))
	for _, entry := range entries {
		if _, ok := egressNameByID[entry.egressID]; !ok && entry.egressName != "" {
			egressNameByID[entry.egressID] = entry.egressName
		}
		if _, ok := targetNameByID[entry.targetID]; !ok && entry.targetName != "" {
			targetNameByID[entry.targetID] = entry.targetName
		}
	}
	for _, key := range keys {
		domains := domainsByMerge[key]
		sort.Strings(domains)
		result.Warnings = append(result.Warnings, PlanIssue{
			Code:     "routing_dns_projection_merged",
			Status:   "warning",
			EgressID: key.egressID,
			Reason: fmt.Sprintf(
				"出口「%s」的目标列表「%s」与「%s」包含重叠域名 %s；RouterOS 不允许同时启用两条相同的 DNS Static 条目，已合并为一条，重叠域名的解析地址将进入「%s」的地址列表。",
				displayName(egressNameByID[key.egressID], key.egressID),
				displayName(targetNameByID[key.winner], key.winner), displayName(targetNameByID[key.loser], key.loser),
				domainListPhrase(domains), displayName(targetNameByID[key.winner], key.winner)),
		})
	}
	return kept
}

// dnsStaticIdentityKey returns the field identity RouterOS uses to reject
// duplicate DNS Static entries. address-list, match-subdomain and comment are
// deliberately excluded: RouterOS ignores them in its duplicate check.
func dnsStaticIdentityKey(fields map[string]string) string {
	return strings.Join([]string{
		fields["name"], fields["type"], fields["forward-to"], fields["regexp"], fields["address"],
	}, "\x00")
}

func domainListPhrase(domains []string) string {
	const maxListed = 3
	parts := make([]string, 0, min(len(domains), maxListed))
	for _, domain := range domains[:min(len(domains), maxListed)] {
		parts = append(parts, domain)
	}
	if len(domains) > maxListed {
		parts = append(parts, fmt.Sprintf("等 %d 个域名", len(domains)))
	}
	return strings.Join(parts, "、")
}

func buildRoutingIngressProjections(result *DesiredResult, add func(string, routeros.MutationMenu, string, string, map[string]string), managerID, deviceID string, defaultScope TrafficIngressScope, allowDefaultScope bool, rules []RoutingRule) (map[string]string, map[string]bool) {
	defaultScope = NormalizeTrafficIngressScopeUnvalidated(defaultScope)
	defaultKey := TrafficIngressScopeKey(defaultScope)
	listByRule := make(map[string]string)
	readyByRule := make(map[string]bool)
	listByScope := make(map[string]string)
	for _, rule := range rules {
		if rule.Enabled && IsDeferredRoutingSource(rule.SourceScope) {
			appendUniquePlanIssues(&result.Blockers, []PlanIssue{routingSourceInterfaceListAllDeferredIssue(rule.ID)})
			continue
		}
		if rule.SourceScope != nil {
			if rule.SourceScope.Kind != RoutingSourceInterface {
				// Device, IP and legacy single-list sources compile directly in
				// buildRoutingMangleFamily. They must never create or depend on
				// the legacy aggregate ingress list.
				continue
			}
			scope, normalizeErr := NormalizeRoutingSourceScope(rule.SourceScope)
			if normalizeErr != nil {
				// compileRoutingSourceMatcher reports the blocker.
				continue
			}
			if _, _, direct := RoutingSourceDirectSelector(scope); direct {
				continue
			}
			// A multi-selector or excluding interface source shares the legacy
			// aggregate-list mechanism: the managed list carries the selected
			// interfaces and interface lists, and exclusions apply a negated
			// src-address-list on top of it.
			if !rule.Enabled {
				continue
			}
			ingressScope := RoutingSourceIngressScope(scope)
			key := TrafficIngressScopeKey(ingressScope)
			listName := listByScope[key]
			if listName == "" {
				listName = ManagedIngressListName(managerID, deviceID)
				logicalSuffix := ""
				if key != defaultKey || !HasTrafficIngress(defaultScope) {
					logicalSuffix = ":" + shortHash("traffic-ingress:"+key, 8)
					listName += "_" + shortHash("traffic-ingress-list:"+key, 8)
				}
				fields := map[string]string{"name": listName}
				if len(ingressScope.InterfaceLists) > 0 {
					fields["include"] = strings.Join(ingressScope.InterfaceLists, ",")
				}
				add("traffic-ingress:list"+logicalSuffix, routeros.MenuInterfaceList, "foundation", "策略流量入口聚合列表", fields)
				for _, interfaceName := range ingressScope.Interfaces {
					add("traffic-ingress:member"+logicalSuffix+":"+interfaceName, routeros.MenuInterfaceListMember, "foundation", "策略流量入口成员 "+cleanReadableLabel(interfaceName), map[string]string{"list": listName, "interface": interfaceName})
				}
				listByScope[key] = listName
			}
			listByRule[rule.ID] = listName
			readyByRule[rule.ID] = true
			continue
		}
		if !rule.Enabled || (rule.Subject.Mode != SubjectModeAll && rule.Subject.Mode != SubjectModeExcluded) {
			continue
		}
		scope := NormalizeTrafficIngressScopeUnvalidated(rule.Ingress)
		if !HasTrafficIngress(scope) && allowDefaultScope {
			scope = defaultScope
		}
		if !HasTrafficIngress(scope) {
			result.Blockers = append(result.Blockers, PlanIssue{Code: "traffic_ingress_required", Status: "blocker", LogicalID: rule.ID, Reason: "策略「" + displayName(rule.Name, rule.ID) + "」需要设置流量入口（来源为「全部」或「排除」时必选）"})
			continue
		}
		key := TrafficIngressScopeKey(scope)
		listName := listByScope[key]
		if listName == "" {
			listName = ManagedIngressListName(managerID, deviceID)
			logicalSuffix := ""
			if key != defaultKey || !HasTrafficIngress(defaultScope) {
				logicalSuffix = ":" + shortHash("traffic-ingress:"+key, 8)
				listName += "_" + shortHash("traffic-ingress-list:"+key, 8)
			}
			fields := map[string]string{"name": listName}
			if len(scope.InterfaceLists) > 0 {
				fields["include"] = strings.Join(scope.InterfaceLists, ",")
			}
			add("traffic-ingress:list"+logicalSuffix, routeros.MenuInterfaceList, "foundation", "策略流量入口聚合列表", fields)
			for _, interfaceName := range scope.Interfaces {
				add("traffic-ingress:member"+logicalSuffix+":"+interfaceName, routeros.MenuInterfaceListMember, "foundation", "策略流量入口成员 "+cleanReadableLabel(interfaceName), map[string]string{"list": listName, "interface": interfaceName})
			}
			listByScope[key] = listName
		}
		listByRule[rule.ID] = listName
		readyByRule[rule.ID] = true
	}
	return listByRule, readyByRule
}

func routingRulesWithTerminalEvidence(rules []RoutingRule, terminals []accesscontrol.Terminal) []RoutingRule {
	byID := make(map[string]accesscontrol.Terminal, len(terminals))
	for _, terminal := range terminals {
		byID[terminal.ID] = terminal
	}
	result := append([]RoutingRule{}, rules...)
	for ruleIndex := range result {
		members := append([]SubjectMember{}, result[ruleIndex].Subject.Members...)
		for memberIndex := range members {
			member := &members[memberIndex]
			if member.Binding != subject.BindingAuto {
				continue
			}
			terminal, ok := byID[member.TerminalID]
			if !ok {
				continue
			}
			if len(member.LastIPv4) == 0 {
				member.LastIPv4 = append([]string{}, terminal.IPv4...)
			}
			if len(member.LastIPv6) == 0 {
				member.LastIPv6 = append([]string{}, terminal.IPv6...)
			}
		}
		result[ruleIndex].Subject.Members = members
	}
	return result
}

func buildRoutingDomainObjects(result *DesiredResult, add func(string, routeros.MutationMenu, string, map[string]string), egress Egress, families []EgressFamily, targets []*routingTargetProjection, egressDisabled, managerID, deviceID string, projectionPriorities map[string]int, dnsStatics *[]routingDNSStaticEntry) {
	alias := firstNonEmptyString(egress.FakeAlias, deterministicFakeAliasForEgress(egress))
	upstream := firstNonEmptyString(egress.DNSUpstream, "1.1.1.1")
	aliasIP, aliasErr := netip.ParseAddr(alias)
	upstreamIP, upstreamErr := netip.ParseAddr(upstream)
	if aliasErr != nil || upstreamErr != nil || aliasIP.Is4() != upstreamIP.Is4() {
		result.Blockers = append(result.Blockers, issue("invalid_dns_transport", "", egress.ID, "Fake DNS 别名和 DNS 上游必须是同一地址族的 IP"))
		return
	}
	forwarder := "rosboard_" + shortHash("forwarder:"+egress.ID, 10)
	forwarderDisabled := "yes"
	if egress.Enabled {
		for _, target := range targets {
			if target.active {
				forwarderDisabled = "no"
				break
			}
		}
	}
	add("forwarder:"+egress.ID, routeros.MenuIPDNSForwarders, "dns", map[string]string{"name": forwarder, "dns-servers": alias, "disabled": forwarderDisabled})
	strategyLabel := "策略 " + cleanReadableLabel(egress.Name)
	for _, target := range targets {
		plainDisabled := "yes"
		if egress.Enabled && target.plainActive {
			plainDisabled = "no"
		}
		keywordDisabled := "yes"
		if egress.Enabled && target.keywordActive {
			keywordDisabled = "no"
		}
		plainPriority, ok := projectionPriorities[egress.ID+"\x00"+target.id]
		if !ok {
			plainPriority = projectionPriorityUnset
		}
		for _, targetRule := range projectionPlainRules(target) {
			matchSubdomain := "no"
			if targetRule.RuleType == "DOMAIN-SUFFIX" {
				matchSubdomain = "yes"
			}
			logicalID := "routing-dns:" + egress.ID + ":" + target.id + ":" + targetRule.RuleType + ":" + targetRule.Domain
			fields := map[string]string{"name": targetRule.Domain, "type": "FWD", "forward-to": forwarder, "address-list": target.list, "disabled": plainDisabled, "match-subdomain": matchSubdomain}
			*dnsStatics = append(*dnsStatics, routingDNSStaticEntry{
				priority: plainPriority, egressID: egress.ID, targetID: target.id,
				ruleType: targetRule.RuleType, domain: targetRule.Domain,
				logicalID: logicalID, label: routingObjectCommentLabel(logicalID, strategyLabel, target),
				fields: fields, egressName: egress.Name, targetName: displayName(target.source.Name, target.id),
			})
		}
		keywordRules := projectionKeywordRules(target)
		if target.keywordList == "" || len(keywordRules) == 0 {
			continue
		}
		for _, keyword := range keywordRules {
			logicalID := "routing-dns:" + egress.ID + ":" + target.id + ":" + keyword.RuleType + ":" + keyword.Domain
			fields := map[string]string{
				"regexp":       routerOSDNSKeywordRegexp(keyword.Domain),
				"type":         "FWD",
				"forward-to":   forwarder,
				"address-list": target.keywordList,
				"disabled":     keywordDisabled,
			}
			*dnsStatics = append(*dnsStatics, routingDNSStaticEntry{
				priority: target.keywordPriority, ruleID: target.keywordRuleID, keyword: true,
				egressID: egress.ID, targetID: target.id, ruleType: keyword.RuleType, domain: keyword.Domain,
				logicalID: logicalID, label: routingObjectCommentLabel(logicalID, strategyLabel, target), fields: fields,
				egressName: egress.Name, targetName: displayName(target.source.Name, target.id),
			})
		}
	}
	dnsTable := ""
	for _, family := range families {
		if aliasIP.Is4() == (family.Family == FamilyIPv4) {
			dnsTable = firstNonEmptyString(family.RouteTable, DefaultRouteTable(managerID, deviceID, egress.ID, family.Family))
			break
		}
	}
	if dnsTable == "" {
		result.Blockers = append(result.Blockers, issue("dns_transport_family_missing", "", egress.ID, "DNS 上游地址族没有对应的已启用出口"))
		return
	}
	// The caller supplies the final route table through the family foundation;
	// the DNS transport rules are stable per Egress and can use the configured
	// family table when it is present.
	for _, family := range families {
		if aliasIP.Is4() != (family.Family == FamilyIPv4) {
			continue
		}
		table := firstNonEmptyString(family.RouteTable, DefaultRouteTable(managerID, deviceID, egress.ID, family.Family))
		addDNSTransport(add, egress.ID, alias, upstream, table, aliasIP.Is4(), egressDisabled)
		break
	}
}

func buildRoutingFamilyFoundation(result *DesiredResult, add func(string, routeros.MutationMenu, string, map[string]string), egress Egress, family EgressFamily, gateway, managerID, deviceID, disabled string) (string, bool) {
	familyName := string(family.Family)
	if family.Family != FamilyIPv4 && family.Family != FamilyIPv6 {
		result.Blockers = append(result.Blockers, issue("invalid_family", familyName, egress.ID, "不支持的地址族"))
		return "", false
	}
	gateway = strings.TrimSpace(gateway)
	if gateway == "" {
		result.Blockers = append(result.Blockers, issue("route_incomplete", familyName, egress.ID, "出口接口或下一跳网关不能为空"))
		return "", false
	}
	autoTable := DefaultRouteTable(managerID, deviceID, egress.ID, family.Family)
	table := firstNonEmptyString(family.RouteTable, autoTable)
	routeMode := firstNonEmptyString(family.RouteMode, egress.FailureMode, "strict")
	if routeMode != "strict" && routeMode != "fallback" && routeMode != "existing" {
		result.Blockers = append(result.Blockers, issue("invalid_route_mode", familyName, egress.ID, "不支持的路由模式"))
		return "", false
	}
	isMain := strings.EqualFold(table, "main")
	if isMain && routeMode == "strict" {
		result.Blockers = append(result.Blockers, issue("main_table_strict_invalid", familyName, egress.ID, "main 路由表不能提供严格断线阻断"))
		return "", false
	}
	if !isMain && table == autoTable {
		add("table:"+egress.ID+":"+familyName, routeros.MenuRoutingTable, "foundation", map[string]string{"name": table, "fib": "yes"})
	}
	if !isMain {
		routeMenu, destination := routeros.MenuIPRoute, "0.0.0.0/0"
		if family.Family == FamilyIPv6 {
			routeMenu, destination = routeros.MenuIPv6Route, "::/0"
		}
		add("route:"+egress.ID+":"+familyName, routeMenu, "routing", map[string]string{"dst-address": destination, "gateway": gateway, "routing-table": table, "distance": "1", "disabled": disabled})
		if routeMode == "strict" {
			add("blackhole:"+egress.ID+":"+familyName, routeMenu, "routing", map[string]string{"dst-address": destination, "routing-table": table, "blackhole": "yes", "distance": "254", "disabled": disabled})
		}
		if routeMode == "fallback" {
			add("fallback:"+egress.ID+":"+familyName, routeros.MenuRoutingRule, "routing", map[string]string{"action": "lookup", "table": table, "routing-mark": table, "disabled": disabled})
			result.Warnings = append(result.Warnings, PlanIssue{Code: "fallback_main_table", Status: "warning", Family: familyName, EgressID: egress.ID, Reason: "WAN 失效时将回落 main 路由表"})
		}
	}
	return table, true
}

func buildRoutingMangleFamily(result *DesiredResult, add func(string, routeros.MutationMenu, string, map[string]string), egress Egress, family EgressFamily, ingressLists map[string]string, ingressReady map[string]bool, table string, targets []*routingTargetProjection, rules []RoutingRule, terminals []accesscontrol.Terminal, egressDisabled, managerID, deviceID string) {
	familyName := string(family.Family)
	block := table == ""
	mangleMenu, filterMenu := routeros.MenuIPFirewallMangle, routeros.MenuIPFirewallFilter
	if family.Family == FamilyIPv6 {
		mangleMenu, filterMenu = routeros.MenuIPv6FirewallMangle, routeros.MenuIPv6FirewallFilter
	}
	sortedRules := sortedRoutingRules(rules)
	usedRouterTargets := make(map[string]bool)
	executionGroups := make(map[string]routingExecutionGroup)
	byTarget := make(map[string]*routingTargetProjection, len(targets))
	for _, target := range targets {
		byTarget[target.id] = target
	}
	for _, rule := range sortedRules {
		if rule.EgressID != egress.ID {
			continue
		}
		ruleTargets := make([]*routingTargetProjection, 0)
		seenTargets := make(map[string]bool)
		for _, targetID := range rule.TargetListIDs {
			target := byTarget[targetID]
			if target == nil || seenTargets[targetID] || !routingTargetSupportsFamily(target, family.Family) || len(routingTargetListsForRule(target, rule)) == 0 {
				continue
			}
			seenTargets[targetID] = true
			ruleTargets = append(ruleTargets, target)
		}
		if len(ruleTargets) == 0 {
			continue
		}
		matcher, ok := compileRoutingSourceMatcher(result, add, rule, family, ingressLists, ingressReady, terminals, egress.Enabled && rule.Enabled, managerID, deviceID)
		if !ok {
			continue
		}
		disabled := "no"
		if !egress.Enabled || !rule.Enabled {
			disabled = "yes"
		}
		effectiveEnabled := egress.Enabled && rule.Enabled
		groupKey := routingExecutionGroupKey(egress, family, table, matcher.boundary, rule, matcher.subjectList, matcher.ingressList, effectiveEnabled)
		group, ok := executionGroups[groupKey]
		if !ok {
			logicalID := "routing-rule-routing:" + egress.ID + ":" + familyName + ":" + matcher.boundary
			if matcher.boundary != "ingress" {
				logicalID += ":" + rule.ID
			}
			if matcher.boundary == "ingress" || matcher.boundary == "excluded" {
				logicalID += ":" + shortHash("ingress:"+matcher.ingressList, 8)
			}
			executionState := "disabled"
			if effectiveEnabled {
				executionState = "enabled"
			}
			logicalID += ":" + executionState
			markPrefix := "rb_"
			if block {
				markPrefix = "rb_bl_"
				logicalID = strings.Replace(logicalID, "routing-rule-routing:", "routing-rule-block:", 1)
			}
			markKey := "routing-execution-mark:" + groupKey
			if block {
				markKey += "\x00" + managerID + "\x00" + deviceID
			}
			group = routingExecutionGroup{
				boundary: matcher.boundary, subjectList: matcher.subjectList, ingressList: matcher.ingressList,
				inInterface: matcher.inInterface, inInterfaceList: matcher.inInterfaceList,
				mark:      markPrefix + shortHash(markKey, 12),
				logicalID: logicalID, enabled: effectiveEnabled,
			}
			executionGroups[groupKey] = group
		}
		for _, target := range ruleTargets {
			for _, targetList := range routingTargetListsForRule(target, rule) {
				fields := map[string]string{"chain": "prerouting", "dst-address-type": "!local", "connection-state": "new", "connection-mark": "no-mark", "dst-address-list": targetList, "action": "mark-connection", "new-connection-mark": group.mark, "passthrough": "yes", "disabled": disabled}
				if matcher.boundary == "ingress" || matcher.boundary == "excluded" {
					fields["in-interface-list"] = matcher.ingressList
				}
				if matcher.inInterface != "" {
					fields["in-interface"] = matcher.inInterface
				}
				if matcher.inInterfaceList != "" {
					fields["in-interface-list"] = matcher.inInterfaceList
				}
				if matcher.subjectList != "" {
					if matcher.boundary == "excluded" {
						fields["src-address-list"] = "!" + matcher.subjectList
					} else {
						fields["src-address-list"] = matcher.subjectList
					}
				}
				logicalID := "routing-rule-connection:" + rule.ID + ":" + familyName + ":" + target.id
				if targetList == target.keywordList {
					logicalID += ":keyword"
				}
				add(logicalID, mangleMenu, "activation", fields)
				recordRoutingConnectionOrder(result, logicalID, rule)
			}
		}
		if rule.Enabled {
			for _, target := range ruleTargets {
				if routingTargetSupportsFamily(target, family.Family) {
					usedRouterTargets[target.id] = true
				}
			}
		}
	}
	if block {
		for _, group := range executionGroups {
			if group.enabled {
				result.Warnings = append(result.Warnings, PlanIssue{Code: "disabled_family_drops_new_connections", Status: "warning", Family: familyName, EgressID: egress.ID, Reason: "关闭的地址族将阻断匹配策略的新连接，不会回落 main；已建立连接可持续至自然结束。DNS 的 A/AAAA 解析不变。"})
				break
			}
		}
	}
	groupKeys := make([]string, 0, len(executionGroups))
	for key := range executionGroups {
		groupKeys = append(groupKeys, key)
	}
	sort.Strings(groupKeys)
	for _, key := range groupKeys {
		group := executionGroups[key]
		disabled := "no"
		if !group.enabled {
			disabled = "yes"
		}
		if block {
			add(group.logicalID, filterMenu, "activation", map[string]string{"chain": "forward", "connection-mark": group.mark, "action": "drop", "disabled": disabled})
			continue
		}
		fields := map[string]string{"chain": "prerouting", "dst-address-type": "!local", "connection-mark": group.mark, "action": "mark-routing", "new-routing-mark": table, "passthrough": "no", "disabled": disabled}
		if group.boundary == "ingress" {
			fields["in-interface-list"] = group.ingressList
		}
		if group.boundary == "direct-interface" {
			fields["in-interface"] = group.inInterface
		}
		if group.boundary == "direct-interface-list" {
			fields["in-interface-list"] = group.inInterfaceList
		}
		if group.boundary == "selected" {
			fields["src-address-list"] = group.subjectList
		}
		if group.boundary == "excluded" {
			fields["in-interface-list"] = group.ingressList
			fields["src-address-list"] = "!" + group.subjectList
		}
		add(group.logicalID, mangleMenu, "activation", fields)
	}
	if !egress.RouterOutput {
		return
	}
	activeTargets := make([]*routingTargetProjection, 0)
	for _, target := range targets {
		if usedRouterTargets[target.id] && routingTargetSupportsFamily(target, family.Family) {
			activeTargets = append(activeTargets, target)
		}
	}
	if len(activeTargets) == 0 {
		return
	}
	markPrefix := "rb_"
	if block {
		markPrefix = "rb_bl_"
	}
	routerKey := "routing-router:" + egress.ID + ":" + familyName
	if block {
		routerKey += "\x00" + managerID + "\x00" + deviceID
	}
	routerMark := markPrefix + shortHash(routerKey, 12)
	for _, target := range activeTargets {
		for _, targetList := range routingTargetListsForRouterOutput(target) {
			logicalID := "routing-router-connection:" + egress.ID + ":" + familyName + ":" + target.id
			if targetList == target.keywordList {
				logicalID += ":keyword"
			}
			add(logicalID, mangleMenu, "activation", map[string]string{"chain": "output", "dst-address-type": "!local", "connection-state": "new", "connection-mark": "no-mark", "dst-address-list": targetList, "action": "mark-connection", "new-connection-mark": routerMark, "passthrough": "yes", "disabled": egressDisabled})
		}
	}
	if block {
		add("routing-router-block:"+egress.ID+":"+familyName, filterMenu, "activation", map[string]string{"chain": "output", "connection-mark": routerMark, "action": "drop", "disabled": egressDisabled})
	} else {
		add("routing-router-routing:"+egress.ID+":"+familyName, mangleMenu, "activation", map[string]string{"chain": "output", "connection-mark": routerMark, "action": "mark-routing", "new-routing-mark": table, "passthrough": "no", "disabled": egressDisabled})
	}
}

func recordRoutingConnectionOrder(result *DesiredResult, logicalID string, rule RoutingRule) {
	if result.routingConnectionOrders == nil {
		result.routingConnectionOrders = make(map[string]routingConnectionOrder)
	}
	result.routingConnectionOrders[logicalID] = routingConnectionOrder{priority: rule.Priority, ruleID: rule.ID, ruleName: rule.Name}
}

func reorderRoutingConnectionObjects(result *DesiredResult) {
	if result == nil || len(result.routingConnectionOrders) == 0 {
		return
	}
	connectionIndicesByMenu := make(map[string][]int)
	noFastTrackIndicesByMenu := make(map[string][]int)
	routingIndicesByMenu := make(map[string][]int)
	for index, object := range result.Objects {
		if _, ok := result.routingConnectionOrders[object.LogicalID]; ok && isRoutingPreroutingConnection(object) {
			connectionIndicesByMenu[object.Menu] = append(connectionIndicesByMenu[object.Menu], index)
		} else if isTrafficNoFastTrackMark(object) {
			noFastTrackIndicesByMenu[object.Menu] = append(noFastTrackIndicesByMenu[object.Menu], index)
		}
		if isRoutingPreroutingRouting(object) {
			routingIndicesByMenu[object.Menu] = append(routingIndicesByMenu[object.Menu], index)
		}
	}
	for menu, connectionIndices := range connectionIndicesByMenu {
		connectionObjects := make([]DesiredObject, len(connectionIndices))
		for index, objectIndex := range connectionIndices {
			connectionObjects[index] = result.Objects[objectIndex]
		}
		sort.SliceStable(connectionObjects, func(i, j int) bool {
			left := result.routingConnectionOrders[connectionObjects[i].LogicalID]
			right := result.routingConnectionOrders[connectionObjects[j].LogicalID]
			if left.priority != right.priority {
				return left.priority < right.priority
			}
			if left.ruleID != right.ruleID {
				return left.ruleID < right.ruleID
			}
			if left.ruleName != right.ruleName {
				return left.ruleName < right.ruleName
			}
			return connectionObjects[i].LogicalID < connectionObjects[j].LogicalID
		})

		noFastTrackIndices := noFastTrackIndicesByMenu[menu]
		noFastTrackObjects := make([]DesiredObject, len(noFastTrackIndices))
		for index, objectIndex := range noFastTrackIndices {
			noFastTrackObjects[index] = result.Objects[objectIndex]
		}

		routingIndices := routingIndicesByMenu[menu]
		routingObjects := make([]DesiredObject, len(routingIndices))
		for index, objectIndex := range routingIndices {
			routingObjects[index] = result.Objects[objectIndex]
		}

		// Keep all source connection/direct/block-guard classifiers in strict
		// rule Priority order ahead of trailing scheduled-block no-FastTrack
		// marks, which in turn stay ahead of all mark-routing rules.
		slots := make([]int, 0, len(connectionIndices)+len(noFastTrackIndices)+len(routingIndices))
		slots = append(slots, connectionIndices...)
		slots = append(slots, noFastTrackIndices...)
		slots = append(slots, routingIndices...)
		sort.Ints(slots)
		objects := make([]DesiredObject, 0, len(slots))
		objects = append(objects, connectionObjects...)
		objects = append(objects, noFastTrackObjects...)
		objects = append(objects, routingObjects...)
		for index, objectIndex := range slots {
			objects[index].Order = result.Objects[objectIndex].Order
			result.Objects[objectIndex] = objects[index]
		}
	}
}

func isRoutingPreroutingConnection(object DesiredObject) bool {
	if object.Fields["chain"] != "prerouting" || object.Fields["connection-mark"] != "no-mark" {
		return false
	}
	if object.Menu != string(routeros.MenuIPFirewallMangle) && object.Menu != string(routeros.MenuIPv6FirewallMangle) {
		return false
	}
	action := object.Fields["action"]
	return action == "mark-connection" || action == "accept"
}

func isTrafficNoFastTrackMark(object DesiredObject) bool {
	return strings.HasPrefix(object.LogicalID, "traffic-sched-nofasttrack:") &&
		(object.Menu == string(routeros.MenuIPFirewallMangle) || object.Menu == string(routeros.MenuIPv6FirewallMangle))
}

func isRoutingPreroutingRouting(object DesiredObject) bool {
	if object.Fields["chain"] != "prerouting" || object.Fields["action"] != "mark-routing" {
		return false
	}
	if object.Menu != string(routeros.MenuIPFirewallMangle) && object.Menu != string(routeros.MenuIPv6FirewallMangle) {
		return false
	}
	return strings.HasPrefix(object.LogicalID, "routing-rule-routing:")
}

func routingExecutionGroupKey(egress Egress, family EgressFamily, table, boundary string, rule RoutingRule, subjectList, ingressList string, enabled bool) string {
	effective := "disabled"
	if enabled {
		effective = "enabled"
	}
	parts := []string{
		egress.ID, string(family.Family), table,
		firstNonEmptyString(family.RouteMode, egress.FailureMode, "strict"),
		boundary, effective,
	}
	if boundary != "ingress" {
		parts = append(parts, rule.ID, subjectList)
	}
	if boundary == "ingress" || boundary == "excluded" {
		parts = append(parts, ingressList)
	}
	if boundary == "direct-interface" || boundary == "direct-interface-list" {
		name := ""
		if rule.SourceScope != nil {
			if scope, err := NormalizeRoutingSourceScope(rule.SourceScope); err == nil {
				if _, directName, direct := RoutingSourceDirectSelector(scope); direct {
					name = directName
				} else {
					name = scope.Name
				}
			}
		}
		parts = append(parts, name)
	}
	return strings.Join(parts, "\x00")
}

func compileRoutingSourceMatcher(result *DesiredResult, add func(string, routeros.MutationMenu, string, map[string]string), rule RoutingRule, family EgressFamily, ingressLists map[string]string, ingressReady map[string]bool, terminals []accesscontrol.Terminal, enabled bool, managerID, deviceID string) (routingSourceMatcher, bool) {
	matcher := routingSourceMatcher{boundary: "ingress", ingressList: ingressLists[rule.ID]}
	if rule.SourceScope != nil {
		scope := rule.SourceScope
		switch scope.Kind {
		case RoutingSourceInterface:
			normalizedScope, normalizeErr := NormalizeRoutingSourceScope(scope)
			if normalizeErr != nil {
				result.Blockers = append(result.Blockers, PlanIssue{Code: "routing_source_invalid", Status: "blocker", Family: string(family.Family), LogicalID: rule.ID, EgressID: rule.EgressID, Reason: normalizeErr.Error()})
				return routingSourceMatcher{}, false
			}
			if directKind, name, direct := RoutingSourceDirectSelector(normalizedScope); direct {
				if directKind == RoutingSourceInterfaceList {
					if IsDeferredRoutingSourceInterfaceListName(name) {
						if rule.Enabled {
							appendUniquePlanIssues(&result.Blockers, []PlanIssue{routingSourceInterfaceListAllDeferredIssue(rule.ID)})
						}
						return routingSourceMatcher{}, false
					}
					return routingSourceMatcher{boundary: "direct-interface-list", inInterfaceList: name}, true
				}
				return routingSourceMatcher{boundary: "direct-interface", inInterface: name}, true
			}
			matcher.boundary = "ingress"
			matcher.ingressList = ingressLists[rule.ID]
			if !ingressReady[rule.ID] || strings.TrimSpace(matcher.ingressList) == "" {
				return routingSourceMatcher{}, false
			}
			if len(normalizedScope.ExcludePrefixes) > 0 {
				// Exclusions are per-family: when no excluded address belongs
				// to this family the matcher stays an unconstrained ingress
				// boundary instead of silently dropping the family.
				excludedRule := rule
				excludedRule.Subject = Subject{Mode: SubjectModeExcluded, Prefixes: append([]string{}, normalizedScope.ExcludePrefixes...)}
				resolution := resolveRoutingSubjectFamily(excludedRule, family.Family, terminals)
				if len(resolution.addresses) > 0 {
					matcher.boundary = "excluded"
					matcher.subjectList = RoutingSubjectListName(managerID, deviceID, rule.ID, family.Family)
					materializeRoutingSubjectList(add, excludedRule, family.Family, matcher.subjectList, enabled, resolution.addresses)
				}
			}
			return matcher, true
		case RoutingSourceInterfaceList:
			if IsDeferredRoutingSourceInterfaceListName(scope.Name) {
				if rule.Enabled {
					appendUniquePlanIssues(&result.Blockers, []PlanIssue{routingSourceInterfaceListAllDeferredIssue(rule.ID)})
				}
				return routingSourceMatcher{}, false
			}
			if strings.TrimSpace(scope.Name) == "" {
				result.Blockers = append(result.Blockers, PlanIssue{Code: "routing_source_invalid", Status: "blocker", Family: string(family.Family), LogicalID: rule.ID, EgressID: rule.EgressID, Reason: "接口列表来源需要一个非空的 RouterOS 接口列表名称"})
				return routingSourceMatcher{}, false
			}
			return routingSourceMatcher{boundary: "direct-interface-list", inInterfaceList: scope.Name}, true
		case RoutingSourceAll:
			if rule.Enabled {
				appendUniquePlanIssues(&result.Blockers, []PlanIssue{routingSourceAllDeferredIssue(rule.ID)})
			}
			return routingSourceMatcher{}, false
		case RoutingSourceDevice, RoutingSourceIP:
			matcher.boundary = "selected"
			matcher.subjectList = RoutingSubjectListName(managerID, deviceID, rule.ID, family.Family)
			if !buildRoutingSubjectListForMode(result, add, rule, family.Family, terminals, matcher.subjectList, enabled, SubjectModeSelected) {
				return routingSourceMatcher{}, false
			}
			return matcher, true
		default:
			result.Blockers = append(result.Blockers, PlanIssue{Code: "routing_source_invalid", Status: "blocker", Family: string(family.Family), LogicalID: rule.ID, EgressID: rule.EgressID, Reason: "策略「" + displayName(rule.Name, rule.ID) + "」使用了不支持的来源类型"})
			return routingSourceMatcher{}, false
		}
	}

	ruleIngressReady := ingressReady[rule.ID]
	switch rule.Subject.Mode {
	case SubjectModeSelected:
		matcher.boundary = "selected"
		matcher.subjectList = RoutingSubjectListName(managerID, deviceID, rule.ID, family.Family)
		if !buildRoutingSubjectListForMode(result, add, rule, family.Family, terminals, matcher.subjectList, enabled, SubjectModeSelected) {
			return routingSourceMatcher{}, false
		}
	case SubjectModeExcluded:
		if !ruleIngressReady || strings.TrimSpace(matcher.ingressList) == "" {
			result.Blockers = append(result.Blockers, PlanIssue{Code: "routing_excluded_requires_ingress", Status: "blocker", Family: string(family.Family), LogicalID: rule.ID, EgressID: rule.EgressID, Reason: "策略「" + displayName(rule.Name, rule.ID) + "」为排除来源模式，需要有效的流量入口范围"})
			return routingSourceMatcher{}, false
		}
		matcher.boundary = "excluded"
		matcher.subjectList = RoutingSubjectListName(managerID, deviceID, rule.ID, family.Family)
		if !buildRoutingSubjectListForMode(result, add, rule, family.Family, terminals, matcher.subjectList, enabled, SubjectModeExcluded) {
			return routingSourceMatcher{}, false
		}
	case SubjectModeAll:
		if !ruleIngressReady || strings.TrimSpace(matcher.ingressList) == "" {
			return routingSourceMatcher{}, false
		}
	default:
		result.Blockers = append(result.Blockers, PlanIssue{Code: "routing_subject_invalid", Status: "blocker", Family: string(family.Family), LogicalID: rule.ID, EgressID: rule.EgressID, Reason: "策略「" + displayName(rule.Name, rule.ID) + "」使用了不支持的来源模式"})
		return routingSourceMatcher{}, false
	}
	return matcher, true
}

func buildRoutingSubjectList(result *DesiredResult, add func(string, routeros.MutationMenu, string, map[string]string), rule RoutingRule, family AddressFamily, terminals []accesscontrol.Terminal, listName string, enabled bool) bool {
	return buildRoutingSubjectListForMode(result, add, rule, family, terminals, listName, enabled, SubjectModeSelected)
}

func buildRoutingSubjectListForMode(result *DesiredResult, add func(string, routeros.MutationMenu, string, map[string]string), rule RoutingRule, family AddressFamily, terminals []accesscontrol.Terminal, listName string, enabled bool, mode string) bool {
	resolution := resolveRoutingSubjectFamily(rule, family, terminals)
	for _, reason := range resolution.memberWarnings {
		result.Warnings = append(result.Warnings, PlanIssue{Code: "routing_subject_member_unresolved", Status: "warning", LogicalID: rule.ID, EgressID: rule.EgressID, Reason: reason})
	}
	if len(resolution.addresses) == 0 {
		appendRoutingSubjectFamilyWarning(result, rule, family, mode, resolution)
		return false
	}
	if mode == SubjectModeExcluded && len(resolution.unresolvedMembers) > 0 {
		appendRoutingSubjectFamilyWarning(result, rule, family, mode, resolution)
		return false
	}
	if mode == SubjectModeSelected && len(resolution.unresolvedMembers) > 0 {
		appendRoutingSubjectFamilyWarning(result, rule, family, mode, resolution)
	}
	materializeRoutingSubjectList(add, rule, family, listName, enabled, resolution.addresses)
	return true
}

func resolveRoutingSubjectFamily(rule RoutingRule, family AddressFamily, terminals []accesscontrol.Terminal) routingSubjectFamilyResolution {
	addresses := make(map[string]bool)
	for _, prefix := range rule.Subject.Prefixes {
		prefixFamily, err := netip.ParsePrefix(prefix)
		if err != nil || !routingSubjectAddressUsable(prefixFamily.Addr(), family) {
			continue
		}
		addresses[prefixFamily.Masked().String()] = true
	}

	terminalLabels := make(map[string]string, len(terminals))
	for _, terminal := range terminals {
		label := strings.TrimSpace(terminal.DisplayName)
		if label == "" {
			label = terminal.ID
		}
		terminalLabels[terminal.ID] = label
	}
	resolution := routingSubjectFamilyResolution{}
	evaluations := accesscontrol.EvaluateMembers(RoutingRuleMembers(rule), terminals)
	for _, evaluation := range evaluations {
		memberLabel := terminalLabels[evaluation.Member.TerminalID]
		if memberLabel == "" {
			memberLabel = evaluation.Member.TerminalID
		}
		if evaluation.State != accesscontrol.MemberResolved && strings.TrimSpace(evaluation.Reason) != "" {
			resolution.memberWarnings = append(resolution.memberWarnings, memberLabel+"："+evaluation.Reason)
		}
		values := evaluation.IPv4
		if family == FamilyIPv6 {
			values = evaluation.IPv6
		}
		memberAddressCount := 0
		for _, value := range values {
			address, err := netip.ParseAddr(value)
			if err != nil || !routingSubjectAddressUsable(address, family) {
				continue
			}
			addresses[address.String()] = true
			memberAddressCount++
		}
		if memberAddressCount == 0 {
			resolution.unresolvedMembers = append(resolution.unresolvedMembers, memberLabel)
		}
	}
	resolution.addresses = make([]string, 0, len(addresses))
	for address := range addresses {
		resolution.addresses = append(resolution.addresses, address)
	}
	sort.Strings(resolution.addresses)
	sort.Strings(resolution.unresolvedMembers)
	uniqueMembers := resolution.unresolvedMembers[:0]
	for _, member := range resolution.unresolvedMembers {
		if len(uniqueMembers) == 0 || uniqueMembers[len(uniqueMembers)-1] != member {
			uniqueMembers = append(uniqueMembers, member)
		}
	}
	resolution.unresolvedMembers = uniqueMembers
	return resolution
}

func routingSubjectAddressUsable(address netip.Addr, family AddressFamily) bool {
	if (family != FamilyIPv4 && family != FamilyIPv6) || address.Zone() != "" || address.Is4() != (family == FamilyIPv4) {
		return false
	}
	return family != FamilyIPv6 || !address.IsLinkLocalUnicast()
}

func appendRoutingSubjectFamilyWarning(result *DesiredResult, rule RoutingRule, family AddressFamily, mode string, resolution routingSubjectFamilyResolution) {
	familyLabel := "IPv4"
	if family == FamilyIPv6 {
		familyLabel = "IPv6"
	}
	memberNames := strings.Join(resolution.unresolvedMembers, "、")
	if mode == SubjectModeExcluded && memberNames != "" {
		result.Warnings = append(result.Warnings, PlanIssue{
			Code: "routing_exclusion_family_unresolved", Status: "warning", LogicalID: rule.ID, EgressID: rule.EgressID,
			Reason: "排除来源中以下设备没有可用的 " + familyLabel + " 地址，为避免扩大匹配，本规则 " + familyLabel + " 部分暂不生效：" + memberNames,
		})
		return
	}
	if len(resolution.addresses) == 0 {
		reason := "该来源当前没有可用的 " + familyLabel + " 地址，本规则 " + familyLabel + " 部分暂不生效"
		if memberNames != "" {
			reason += " 未解析来源：" + memberNames
		}
		result.Warnings = append(result.Warnings, PlanIssue{Code: "routing_subject_unresolved", Status: "warning", LogicalID: rule.ID, EgressID: rule.EgressID, Reason: reason})
		return
	}
	if mode == SubjectModeSelected && memberNames != "" {
		result.Warnings = append(result.Warnings, PlanIssue{
			Code: "routing_subject_family_partial", Status: "warning", LogicalID: rule.ID, EgressID: rule.EgressID,
			Reason: "该来源仅有部分可用的 " + familyLabel + " 地址，本规则 " + familyLabel + " 部分仅匹配已解析来源；未解析来源：" + memberNames,
		})
	}
}

func materializeRoutingSubjectList(add func(string, routeros.MutationMenu, string, map[string]string), rule RoutingRule, family AddressFamily, listName string, enabled bool, values []string) {
	sort.Strings(values)
	disabled := "yes"
	if enabled {
		disabled = "no"
	}
	menu := routeros.MenuIPFirewallAddressList
	if family == FamilyIPv6 {
		menu = routeros.MenuIPv6FirewallAddressList
	}
	for _, value := range values {
		logicalID := "routing-subject:" + rule.ID + ":" + string(family) + ":" + value
		add(logicalID, menu, "foundation", map[string]string{"list": listName, "address": value, "disabled": disabled})
	}
}

func routingTargetSupportsFamily(target *routingTargetProjection, family AddressFamily) bool {
	if target == nil {
		return false
	}
	if target.source.Kind == KindDomain {
		return true
	}
	for _, rule := range target.rules {
		if ipRuleFamily(rule.RuleType) == family {
			return true
		}
	}
	return false
}

func routingTargetListsForRule(target *routingTargetProjection, rule RoutingRule) []string {
	if target == nil {
		return nil
	}
	if target.source.Kind != KindDomain {
		if len(target.rules) == 0 {
			return nil
		}
		return []string{target.list}
	}
	result := make([]string, 0, 2)
	if len(projectionPlainRules(target)) > 0 {
		result = append(result, target.list)
	}
	if rule.IncludeKeywordDomains && len(projectionKeywordRules(target)) > 0 && target.keywordList != "" {
		result = append(result, target.keywordList)
	}
	return result
}

func routingTargetListsForRouterOutput(target *routingTargetProjection) []string {
	if target == nil {
		return nil
	}
	result := make([]string, 0, 2)
	if target.source.Kind != KindDomain && target.list != "" {
		result = append(result, target.list)
	}
	if target.source.Kind == KindDomain && len(projectionPlainRules(target)) > 0 && target.list != "" {
		result = append(result, target.list)
	}
	if target.keywordList != "" && len(projectionKeywordRules(target)) > 0 && target.keywordActive {
		result = append(result, target.keywordList)
	}
	return result
}

func projectionPlainRules(target *routingTargetProjection) []SourceRule {
	if target == nil {
		return nil
	}
	if target.plainRules != nil || target.keywordList != "" {
		return target.plainRules
	}
	return domainPlainRules(target.rules)
}

func projectionKeywordRules(target *routingTargetProjection) []SourceRule {
	if target == nil {
		return nil
	}
	if target.keywordRules != nil || target.keywordList != "" {
		return target.keywordRules
	}
	return domainKeywordRules(target.rules)
}

func sortedRoutingRules(rules []RoutingRule) []RoutingRule {
	result := append([]RoutingRule{}, rules...)
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Priority != result[j].Priority {
			return result[i].Priority < result[j].Priority
		}
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		return result[i].ID < result[j].ID
	})
	return result
}

func sortedRoutingTargets(targets map[string]*routingTargetProjection) []*routingTargetProjection {
	result := make([]*routingTargetProjection, 0, len(targets))
	for _, target := range targets {
		result = append(result, target)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].id < result[j].id })
	return result
}

func sortedBoolKeys(values map[string]bool) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func RoutingTargetListName(managerID, deviceID, egressID, targetID string) string {
	return "rb_rt_" + shortHash("routing-target-list:"+managerID+":"+deviceID+":"+egressID+":"+targetID, 12)
}

func RoutingKeywordTargetListName(managerID, deviceID, egressID, targetID string) string {
	return "rb_rtk_" + shortHash("routing-keyword-target-list:"+managerID+":"+deviceID+":"+egressID+":"+targetID, 12)
}

// RoutingTargetListNameForSource keeps custom target projections hash-only,
// while giving preset projections a stable, readable slug derived from the
// preset ID (never its editable display name).
func RoutingTargetListNameForSource(managerID, deviceID, egressID string, source Source) string {
	if source.Type == TargetSourceTypePreset && strings.TrimSpace(source.PresetID) != "" {
		suffix := "d"
		if source.Kind == KindIP {
			suffix = "ip"
		}
		slug := readableNameKey(source.PresetID, "preset", 24)
		return "rb_rt_" + shortHash("routing-target-list:"+managerID+":"+deviceID+":"+egressID+":"+source.ID, 6) + "_" + slug + "_" + suffix
	}
	return RoutingTargetListName(managerID, deviceID, egressID, source.ID)
}

func routingTargetKindLabel(kind string) string {
	if kind == KindIP {
		return "IP"
	}
	return "域名"
}

func routingTargetKindsLabel(targets []*routingTargetProjection) string {
	kinds := make(map[string]bool)
	for _, target := range targets {
		if target != nil {
			kinds[routingTargetKindLabel(target.source.Kind)] = true
		}
	}
	labels := make([]string, 0, len(kinds))
	for _, kind := range []string{"域名", "IP"} {
		if kinds[kind] {
			labels = append(labels, kind)
		}
	}
	return strings.Join(labels, "/")
}

func routingObjectCommentLabel(logicalID, strategyLabel string, target *routingTargetProjection) string {
	prefix := logicalID
	if index := strings.IndexByte(prefix, ':'); index >= 0 {
		prefix = prefix[:index]
	}
	targetLabel := ""
	if target != nil {
		targetLabel = " · " + routingTargetNameLabel(target.source.Name) + " " + routingTargetKindLabel(target.source.Kind)
	}
	switch prefix {
	case "routing-rule-connection":
		return "入口连接标记 · " + strategyLabel + targetLabel
	case "routing-router-connection":
		return "路由器连接标记 · " + strategyLabel + targetLabel
	case "routing-rule-routing":
		return "入口路由标记 · " + strategyLabel + " · " + routingFamilyLabel(logicalID)
	case "routing-router-routing":
		return "路由器路由标记 · " + strategyLabel + " · " + routingFamilyLabel(logicalID)
	case "routing-rule-block":
		return "入口地址族阻断 · " + strategyLabel + " · " + routingFamilyLabel(logicalID)
	case "routing-router-block":
		return "路由器地址族阻断 · " + strategyLabel + " · " + routingFamilyLabel(logicalID)
	case "routing-target-addr":
		return "目标地址 · " + strategyLabel + targetLabel
	case "routing-dns":
		return "目标 DNS · " + strategyLabel + targetLabel
	default:
		label := strategyLabel + " · " + managedObjectPurpose(logicalID)
		if family := routingObjectFamily(logicalID); family != "" {
			label += " · " + routingFamilyLabel(logicalID)
		}
		return label
	}
}

func routingTargetNameLabel(name string) string {
	label := cleanReadableLabel(name)
	for _, suffix := range []string{"域名", "IP", "Domain"} {
		if strings.HasSuffix(label, " · "+suffix) {
			return strings.TrimSpace(strings.TrimSuffix(label, " · "+suffix))
		}
	}
	return label
}

func routingFamilyLabel(logicalID string) string {
	switch routingObjectFamily(logicalID) {
	case string(FamilyIPv4):
		return "IPv4"
	case string(FamilyIPv6):
		return "IPv6"
	default:
		return ""
	}
}

func routingObjectFamily(logicalID string) string {
	for _, part := range strings.Split(logicalID, ":") {
		if part == string(FamilyIPv4) || part == string(FamilyIPv6) {
			return part
		}
	}
	return ""
}

func RoutingSubjectListName(managerID, deviceID, ruleID string, family AddressFamily) string {
	return "rb_sub_" + shortHash("routing-subject-list:"+managerID+":"+deviceID+":"+ruleID+":"+string(family), 12)
}
