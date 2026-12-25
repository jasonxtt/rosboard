package policyv2

import (
	"rosboard/internal/accesscontrol"
	"rosboard/internal/routeros"
)

// buildRoutingMangleFamily drives the production mangle compiler for a single
// egress and family, so focused tests do not need a whole desired state.
func buildRoutingMangleFamily(result *DesiredResult, add func(string, routeros.MutationMenu, string, map[string]string), egress Egress, family EgressFamily, ingressLists map[string]string, ingressReady map[string]bool, table string, targets []*routingTargetProjection, rules []RoutingRule, terminals []accesscontrol.Terminal, _, managerID, deviceID string) {
	if len(egress.Families) == 0 {
		egress.Families = []EgressFamily{family}
	}
	sharedTargets := make(map[string]*routingTargetProjection, len(targets))
	for _, target := range targets {
		sharedTargets[target.id] = target
	}
	owned := make([]RoutingRule, 0, len(rules))
	matchers := make(map[string]routingSourceMatcher, len(rules))
	for _, rule := range sortedRoutingRules(rules) {
		if rule.EgressID != egress.ID || len(unifiedRuleTargetsForFamily(rule, sharedTargets, family.Family)) == 0 {
			continue
		}
		owned = append(owned, rule)
		if matcher, ok := compileUnifiedSourceMatcher(result, add, rule, family.Family, accesscontrol.Scope{}, ingressLists, ingressReady, terminals, egress.Enabled && rule.Enabled, managerID, deviceID); ok {
			matchers[rule.ID] = matcher
		}
	}
	addUnlabelled := func(logicalID string, menu routeros.MutationMenu, phase, _ string, fields map[string]string) {
		add(logicalID, menu, phase, fields)
	}
	buildUnifiedMangleFamily(result, addUnlabelled, family.Family, owned, []Egress{egress}, map[string]Egress{egress.ID: egress},
		map[string]map[AddressFamily]string{egress.ID: {family.Family: table}}, sharedTargets, matchers, "", managerID, deviceID)
}
