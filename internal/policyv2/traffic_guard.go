package policyv2

import (
	"fmt"
	"strings"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/routeros"
)

const sharedTargetOwnerEgressID = "_shared"

func TrafficLocalListName(managerID, deviceID string, family AddressFamily) string {
	return "rb_loc_" + shortHash("traffic-local-list:"+managerID+":"+deviceID+":"+string(family), 12)
}

func TrafficGuardChainName(managerID, deviceID string, family AddressFamily) string {
	return "rb_tfg_" + shortHash("traffic-guard-chain:"+managerID+":"+deviceID+":"+string(family), 12)
}

func TrafficDenyChainName(managerID, deviceID string, family AddressFamily) string {
	return "rb_tfd_" + shortHash("traffic-deny-chain:"+managerID+":"+deviceID+":"+string(family), 12)
}

func TrafficInternetEgressListName(managerID, deviceID string, family AddressFamily) string {
	return "rb_ine_" + shortHash("traffic-internet-egress:"+managerID+":"+deviceID+":"+string(family), 12)
}

func TrafficRuleInternetEgressListName(managerID, deviceID, ruleID string) string {
	return "rb_ri_" + shortHash("traffic-rule-internet-egress:"+managerID+":"+deviceID+":"+ruleID, 12)
}

func TrafficDefaultForwarderName(managerID, deviceID string) string {
	return "rb_dns_" + shortHash("traffic-default-forwarder:"+managerID+":"+deviceID, 12)
}

func TrafficNoFastTrackMark(managerID, deviceID, ruleID string, family AddressFamily) string {
	return "rb_nf_" + shortHash("traffic-nofasttrack:"+managerID+":"+deviceID+":"+ruleID+":"+string(family), 12)
}

func isTrafficGuardTopJump(object DesiredObject) bool {
	return strings.HasPrefix(object.LogicalID, "traffic-guard:jump:")
}

func isTopPriorityRoutingFilter(object DesiredObject) bool {
	return isRoutingBlockFilter(object) || isTrafficGuardTopJump(object)
}

func trafficRuleScheduleMatchers(rule RoutingRule) ([]string, error) {
	matchers, err := accesscontrol.CompileSchedule(rule.Schedule)
	if err != nil {
		return nil, err
	}
	if len(matchers) == 0 {
		return []string{""}, nil
	}
	return matchers, nil
}

func trafficScheduleSuffix(timeMatcher string, index int) string {
	if strings.TrimSpace(timeMatcher) == "" {
		return ""
	}
	return fmt.Sprintf(":w%d", index)
}

func applyMangleSourceMatcher(fields map[string]string, matcher routingSourceMatcher) {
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
}

func applyFilterSourceMatcher(fields map[string]string, matcher routingSourceMatcher, inbound bool) {
	if !inbound {
		applyMangleSourceMatcher(fields, matcher)
		return
	}
	if matcher.boundary == "ingress" || matcher.boundary == "excluded" {
		fields["out-interface-list"] = matcher.ingressList
	}
	if matcher.inInterface != "" {
		fields["out-interface"] = matcher.inInterface
	}
	if matcher.inInterfaceList != "" {
		fields["out-interface-list"] = matcher.inInterfaceList
	}
	if matcher.subjectList != "" {
		if matcher.boundary == "excluded" {
			fields["dst-address-list"] = "!" + matcher.subjectList
		} else {
			fields["dst-address-list"] = matcher.subjectList
		}
	}
}

func buildTrafficGuardFamily(
	result *DesiredResult,
	add func(string, routeros.MutationMenu, string, string, map[string]string),
	family AddressFamily,
	sortedRules []RoutingRule,
	egressByID map[string]Egress,
	targetsByID map[string]*routingTargetProjection,
	matchersByRule map[string]routingSourceMatcher,
	localListName string,
	wanEgresses []string,
	wanEgressIssue string,
	customRuleEgresses map[string][]string,
	managerID, deviceID string,
) {
	familyName := string(family)
	filterMenu := routeros.MenuIPFirewallFilter
	if family == FamilyIPv6 {
		filterMenu = routeros.MenuIPv6FirewallFilter
	}

	// Find the last enabled block rule that actually applies to this family.
	lastBlockIndex := -1
	for index, rule := range sortedRules {
		if !rule.Enabled || !rule.IsBlock() {
			continue
		}
		if _, hasMatcher := matchersByRule[rule.ID]; !hasMatcher {
			continue
		}
		if rule.IsInternetTarget() {
			if rule.HasCustomInternetInterfaces() {
				if len(customRuleEgresses[rule.ID]) > 0 {
					lastBlockIndex = index
				}
				continue
			}
			if len(wanEgresses) == 0 {
				reason := strings.TrimSpace(wanEgressIssue)
				if reason == "" {
					reason = "无法确认 " + familyName + " 的实际互联网出口接口，暂未应用整个互联网阻断规则。"
				}
				appendUniquePlanIssues(&result.Blockers, []PlanIssue{{
					Code: "access_internet_egress_unavailable", Status: "blocker", Family: familyName, LogicalID: rule.ID, Reason: reason,
				}})
				continue
			}
			lastBlockIndex = index
			continue
		}
		if len(unifiedRuleTargetsForFamily(rule, targetsByID, family)) > 0 {
			lastBlockIndex = index
		}
	}
	if lastBlockIndex < 0 {
		return
	}

	guardChain := TrafficGuardChainName(managerID, deviceID, family)
	denyChain := TrafficDenyChainName(managerID, deviceID, family)
	wanListName := ""
	if len(wanEgresses) > 1 {
		wanListName = TrafficInternetEgressListName(managerID, deviceID, family)
	}

	add(
		"traffic-guard:jump:"+familyName,
		filterMenu,
		"activation",
		"流量规则阻断守卫入口 · "+routingFamilyLabel(familyName),
		map[string]string{
			"chain":       "forward",
			"action":      "jump",
			"jump-target": guardChain,
			"disabled":    "no",
		},
	)

	emittedAnyBlock := false
	for index := 0; index <= lastBlockIndex; index++ {
		rule := sortedRules[index]
		if !rule.Enabled {
			continue
		}
		matcher, hasMatcher := matchersByRule[rule.ID]
		if !hasMatcher {
			continue
		}
		timeMatchers, scheduleErr := trafficRuleScheduleMatchers(rule)
		if scheduleErr != nil {
			result.Blockers = append(result.Blockers, PlanIssue{
				Code: "invalid_rule_schedule", Status: "blocker", Family: familyName, LogicalID: rule.ID, Reason: scheduleErr.Error(),
			})
			continue
		}
		ruleLabel := cleanReadableLabel(displayName(rule.Name, rule.ID))

		if rule.IsBlock() {
			if rule.IsInternetTarget() {
				ruleEgresses := wanEgresses
				ruleEgressList := wanListName
				if rule.HasCustomInternetInterfaces() {
					ruleEgresses = customRuleEgresses[rule.ID]
					ruleEgressList = ""
					if len(ruleEgresses) > 1 {
						ruleEgressList = TrafficRuleInternetEgressListName(managerID, deviceID, rule.ID)
					}
				}
				if len(ruleEgresses) == 0 {
					continue
				}
				emittedAnyBlock = true
				for windowIndex, timeMatcher := range timeMatchers {
					suffix := trafficScheduleSuffix(timeMatcher, windowIndex)
					for _, inbound := range []bool{false, true} {
						dir := "out"
						dirLabel := "出站"
						ifaceField := "out-interface"
						remoteAddrField := "dst-address-list"
						if inbound {
							dir = "in"
							dirLabel = "回程"
							ifaceField = "in-interface"
							remoteAddrField = "src-address-list"
						}
						fields := map[string]string{
							"chain":       guardChain,
							"action":      "jump",
							"jump-target": denyChain,
							"disabled":    "no",
						}
						applyFilterSourceMatcher(fields, matcher, inbound)
						// Always exclude private/LAN/RFC6598/ULA destinations so
						// WireGuard private mesh traffic is never blocked even when
						// the tunnel interface also carries a default route.
						if localListName != "" {
							fields[remoteAddrField] = "!" + localListName
						}
						if ruleEgressList != "" {
							fields[ifaceField+"-list"] = ruleEgressList
						} else {
							fields[ifaceField] = ruleEgresses[0]
						}
						if timeMatcher != "" {
							fields["time"] = timeMatcher
						}
						add(
							"traffic-guard:rule:"+rule.ID+":"+familyName+":internet:"+dir+suffix,
							filterMenu,
							"activation",
							"流量阻断 · "+ruleLabel+" · 整个互联网 "+dirLabel,
							fields,
						)
					}
				}
				continue
			}
			for _, target := range unifiedRuleTargetsForFamily(rule, targetsByID, family) {
				for _, targetList := range routingTargetListsForRule(target, rule) {
					emittedAnyBlock = true
					kwSuffix := ""
					if targetList == target.keywordList {
						kwSuffix = ":keyword"
					}
					for windowIndex, timeMatcher := range timeMatchers {
						suffix := trafficScheduleSuffix(timeMatcher, windowIndex)
						for _, inbound := range []bool{false, true} {
							dir := "out"
							dirLabel := "出站"
							targetField := "dst-address-list"
							if inbound {
								dir = "in"
								dirLabel = "回程"
								targetField = "src-address-list"
							}
							fields := map[string]string{
								"chain":       guardChain,
								targetField:   targetList,
								"action":      "jump",
								"jump-target": denyChain,
								"disabled":    "no",
							}
							applyFilterSourceMatcher(fields, matcher, inbound)
							if timeMatcher != "" {
								fields["time"] = timeMatcher
							}
							add(
								"traffic-guard:rule:"+rule.ID+":"+familyName+":target:"+target.id+kwSuffix+":"+dir+suffix,
								filterMenu,
								"activation",
								"流量阻断 · "+ruleLabel+" · "+routingTargetNameLabel(target.source.Name)+" "+dirLabel,
								fields,
							)
						}
					}
				}
			}
			continue
		}

		// Higher-priority egress or direct rule sitting above a block rule:
		// emit `action=return` so matching packets bypass lower-priority blocks.
		if rule.UsesEgress() {
			egress, ok := egressByID[rule.EgressID]
			if !ok || egress.PendingDeletion || !egress.Enabled || !familyEnabled(enabledFamilies(egress.Families), family) {
				continue
			}
		}
		actionLabel := "直连放行"
		if rule.UsesEgress() {
			actionLabel = "优先分流放行"
		}
		if rule.IsInternetTarget() {
			if localListName == "" {
				continue
			}
			for windowIndex, timeMatcher := range timeMatchers {
				suffix := trafficScheduleSuffix(timeMatcher, windowIndex)
				for _, inbound := range []bool{false, true} {
					dir := "out"
					dirLabel := "出站"
					targetField := "dst-address-list"
					if inbound {
						dir = "in"
						dirLabel = "回程"
						targetField = "src-address-list"
					}
					fields := map[string]string{
						"chain":     guardChain,
						targetField: "!" + localListName,
						"action":    "return",
						"disabled":  "no",
					}
					applyFilterSourceMatcher(fields, matcher, inbound)
					if timeMatcher != "" {
						fields["time"] = timeMatcher
					}
					add(
						"traffic-guard:allow:"+rule.ID+":"+familyName+":internet:"+dir+suffix,
						filterMenu,
						"activation",
						actionLabel+" · "+ruleLabel+" · 整个互联网 "+dirLabel,
						fields,
					)
				}
			}
			continue
		}
		for _, target := range unifiedRuleTargetsForFamily(rule, targetsByID, family) {
			for _, targetList := range routingTargetListsForRule(target, rule) {
				kwSuffix := ""
				if targetList == target.keywordList {
					kwSuffix = ":keyword"
				}
				for windowIndex, timeMatcher := range timeMatchers {
					suffix := trafficScheduleSuffix(timeMatcher, windowIndex)
					for _, inbound := range []bool{false, true} {
						dir := "out"
						dirLabel := "出站"
						targetField := "dst-address-list"
						if inbound {
							dir = "in"
							dirLabel = "回程"
							targetField = "src-address-list"
						}
						fields := map[string]string{
							"chain":     guardChain,
							targetField: targetList,
							"action":    "return",
							"disabled":  "no",
						}
						applyFilterSourceMatcher(fields, matcher, inbound)
						if timeMatcher != "" {
							fields["time"] = timeMatcher
						}
						add(
							"traffic-guard:allow:"+rule.ID+":"+familyName+":target:"+target.id+kwSuffix+":"+dir+suffix,
							filterMenu,
							"activation",
							actionLabel+" · "+ruleLabel+" · "+routingTargetNameLabel(target.source.Name)+" "+dirLabel,
							fields,
						)
					}
				}
			}
		}
	}

	if !emittedAnyBlock {
		return
	}
	add("traffic-guard:deny:"+familyName+":tcp", filterMenu, "activation", "流量阻断 TCP 重置 · "+routingFamilyLabel(familyName), map[string]string{
		"chain": denyChain, "protocol": "tcp", "action": "reject", "reject-with": "tcp-reset", "disabled": "no",
	})
	add("traffic-guard:deny:"+familyName+":udp", filterMenu, "activation", "流量阻断 UDP 丢弃 · "+routingFamilyLabel(familyName), map[string]string{
		"chain": denyChain, "protocol": "udp", "action": "drop", "disabled": "no",
	})
	add("traffic-guard:deny:"+familyName+":other", filterMenu, "activation", "流量阻断其他协议丢弃 · "+routingFamilyLabel(familyName), map[string]string{
		"chain": denyChain, "action": "drop", "disabled": "no",
	})
}

func unifiedRuleTargetsForFamily(rule RoutingRule, targetsByID map[string]*routingTargetProjection, family AddressFamily) []*routingTargetProjection {
	result := make([]*routingTargetProjection, 0, len(rule.TargetListIDs))
	seen := make(map[string]bool, len(rule.TargetListIDs))
	for _, targetID := range rule.TargetListIDs {
		target := targetsByID[targetID]
		if target == nil || seen[targetID] || !routingTargetSupportsFamily(target, family) || len(routingTargetListsForRule(target, rule)) == 0 {
			continue
		}
		seen[targetID] = true
		result = append(result, target)
	}
	return result
}
