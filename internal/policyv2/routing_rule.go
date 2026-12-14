package policyv2

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/subject"
)

const (
	RoutingRuleAuthorityKey = "routing_rules_authoritative"
	RoutingRuleAuthorityV1  = "v1"

	UnifiedTrafficRulesMigrationKey = "traffic_rules_unified"
	UnifiedTrafficRulesMigrationV1  = "v1"

	RuleActionEgress = "egress"
	RuleActionDirect = "direct"
	RuleActionBlock  = "block"

	RuleTargetScopeTargets  = "targets"
	RuleTargetScopeInternet = "internet"

	SubjectModeAll      = subject.ModeAll
	SubjectModeSelected = subject.ModeSelected
	SubjectModeExcluded = subject.ModeExcluded
)

var (
	ErrRoutingRuleNotFound            = errors.New("流量规则不存在")
	ErrRoutingRuleInUse               = errors.New("流量规则仍被引用")
	ErrRoutingExcludedRequiresIngress = errors.New("排除来源的规则需要有效的流量入口")
)

// Subject is the shared client-subject core. RoutingRule and AccessRule keep
// their own persistence and policy semantics around this value.
type Subject = subject.Subject
type SubjectMember = subject.Member

// RoutingRule is the authoritative unified traffic rule relating a source,
// target scope (target lists or whole internet), optional weekly schedule,
// priority, and action (egress, direct, or block).
type RoutingRule struct {
	ID                    string                       `json:"id"`
	Name                  string                       `json:"name"`
	Action                string                       `json:"action"`
	Subject               Subject                      `json:"subject"`
	Ingress               TrafficIngressScope          `json:"ingress"`
	SourceScope           *RoutingSourceScope          `json:"sourceScope,omitempty"`
	TargetScope           string                       `json:"targetScope"`
	TargetListIDs         []string                     `json:"targetListIds"`
	InternetInterfaces    []string                     `json:"internetInterfaces,omitempty"`
	EgressID              string                       `json:"egressId"`
	Schedule              accesscontrol.AccessSchedule `json:"schedule"`
	Priority              int                          `json:"priority"`
	Enabled               bool                         `json:"enabled"`
	IncludeKeywordDomains bool                         `json:"includeKeywordDomains"`
	Revision              int64                        `json:"revision"`
	CreatedAt             time.Time                    `json:"-"`
	UpdatedAt             time.Time                    `json:"-"`
}

func (rule RoutingRule) EffectiveAction() string {
	switch strings.ToLower(strings.TrimSpace(rule.Action)) {
	case "", RuleActionEgress:
		return RuleActionEgress
	case RuleActionDirect:
		return RuleActionDirect
	case RuleActionBlock:
		return RuleActionBlock
	default:
		return strings.ToLower(strings.TrimSpace(rule.Action))
	}
}

func (rule RoutingRule) EffectiveTargetScope() string {
	switch strings.ToLower(strings.TrimSpace(rule.TargetScope)) {
	case "", RuleTargetScopeTargets:
		return RuleTargetScopeTargets
	case RuleTargetScopeInternet:
		return RuleTargetScopeInternet
	default:
		return strings.ToLower(strings.TrimSpace(rule.TargetScope))
	}
}

func (rule RoutingRule) UsesEgress() bool {
	return rule.EffectiveAction() == RuleActionEgress
}

func (rule RoutingRule) IsDirect() bool {
	return rule.EffectiveAction() == RuleActionDirect
}

func (rule RoutingRule) IsBlock() bool {
	return rule.EffectiveAction() == RuleActionBlock
}

func (rule RoutingRule) IsInternetTarget() bool {
	return rule.EffectiveTargetScope() == RuleTargetScopeInternet
}

func (rule RoutingRule) HasCustomInternetInterfaces() bool {
	return rule.IsBlock() && rule.IsInternetTarget() && len(rule.InternetInterfaces) > 0
}

func (rule RoutingRule) IsScheduled() bool {
	normalized, err := accesscontrol.NormalizeSchedule(rule.Schedule)
	return err == nil && normalized.Mode == accesscontrol.ScheduleModeWeekly && len(normalized.Windows) > 0
}

// RoutingRuleRepository is optional on the legacy Repository interface so
// existing narrow fakes remain source-compatible during the migration.
type RoutingRuleRepository interface {
	EnsureRoutingRulesMigrated(context.Context) error
	RoutingAuthority(context.Context) (string, error)
	ListRoutingRules(context.Context) ([]RoutingRule, error)
	GetRoutingRule(context.Context, string) (RoutingRule, error)
	SaveRoutingRule(context.Context, RoutingRule) (RoutingRule, error)
	DeleteRoutingRule(context.Context, string, int64) error
}

// RoutingRuleReorderRepository persists an atomic full-list priority reorder.
type RoutingRuleReorderRepository interface {
	ReorderRoutingRules(context.Context, []string) ([]RoutingRule, error)
}

// RoutingRuleResolutionRepository persists confirmed auto-follow member IP
// resolutions for unified traffic rules after RouterOS verification succeeds.
type RoutingRuleResolutionRepository interface {
	SaveRoutingRuleMemberResolutions(context.Context, []accesscontrol.MemberResolution) error
}

// UnifiedTrafficRulesMigrator exposes the one-time legacy access-control
// migration into the unified routing-rules authority.
type UnifiedTrafficRulesMigrator interface {
	EnsureUnifiedTrafficRulesMigrated(context.Context) error
	UnifiedTrafficRulesMigrated(context.Context) (bool, error)
}

func NormalizeRoutingRule(rule RoutingRule) (RoutingRule, error) {
	rule.ID = strings.TrimSpace(rule.ID)
	rule.Name = strings.TrimSpace(rule.Name)
	rule.Action = rule.EffectiveAction()
	rule.TargetScope = rule.EffectiveTargetScope()
	rule.EgressID = strings.TrimSpace(rule.EgressID)
	if rule.ID == "" {
		return RoutingRule{}, errors.New("规则缺少 ID")
	}
	if rule.Name == "" {
		return RoutingRule{}, errors.New("规则名称不能为空")
	}
	switch rule.Action {
	case RuleActionEgress:
		if rule.EgressID == "" {
			return RoutingRule{}, errors.New("指定出口规则缺少出口")
		}
	case RuleActionDirect, RuleActionBlock:
		rule.EgressID = ""
	default:
		return RoutingRule{}, fmt.Errorf("不支持的规则动作 %q（仅支持 egress、direct 或 block）", rule.Action)
	}
	var err error
	rule.Schedule, err = accesscontrol.NormalizeSchedule(rule.Schedule)
	if err != nil {
		return RoutingRule{}, err
	}
	seen := make(map[string]bool, len(rule.TargetListIDs))
	targets := make([]string, 0, len(rule.TargetListIDs))
	for _, targetID := range rule.TargetListIDs {
		targetID = strings.TrimSpace(targetID)
		if targetID == "" || seen[targetID] {
			continue
		}
		seen[targetID] = true
		targets = append(targets, targetID)
	}
	sort.Strings(targets)
	switch rule.TargetScope {
	case RuleTargetScopeInternet:
		if len(targets) != 0 {
			return RoutingRule{}, errors.New("「整个互联网」规则不能引用目标列表")
		}
		rule.TargetListIDs = []string{}
		rule.IncludeKeywordDomains = false
		if rule.IsBlock() {
			seenIfaces := make(map[string]bool, len(rule.InternetInterfaces))
			ifaces := make([]string, 0, len(rule.InternetInterfaces))
			for _, raw := range rule.InternetInterfaces {
				name := strings.TrimSpace(raw)
				if name == "" || seenIfaces[name] {
					continue
				}
				seenIfaces[name] = true
				ifaces = append(ifaces, name)
			}
			sort.Strings(ifaces)
			rule.InternetInterfaces = ifaces
		} else {
			rule.InternetInterfaces = nil
		}
	case RuleTargetScopeTargets:
		if len(targets) == 0 {
			return RoutingRule{}, errors.New("目标列表规则至少需要一个目标列表")
		}
		rule.TargetListIDs = targets
		rule.InternetInterfaces = nil
	default:
		return RoutingRule{}, fmt.Errorf("不支持的目标范围 %q（仅支持 targets 或 internet）", rule.TargetScope)
	}
	if rule.SourceScope != nil {
		normalizedScope, scopeErr := NormalizeRoutingSourceScope(rule.SourceScope)
		if scopeErr != nil {
			return RoutingRule{}, scopeErr
		}
		rule.SourceScope = normalizedScope
		if normalizedScope.Kind == RoutingSourceInterface || normalizedScope.Kind == RoutingSourceInterfaceList || normalizedScope.Kind == RoutingSourceAll {
			// A modern typed selector may omit the compatibility projection. An
			// explicitly supplied non-all Subject remains invalid rather than
			// being silently discarded.
			if strings.TrimSpace(rule.Subject.Mode) == "" && len(rule.Subject.Members) == 0 && len(rule.Subject.Prefixes) == 0 {
				rule.Subject = Subject{Mode: SubjectModeAll}
			}
		}
	}
	rule.Subject, err = subject.Normalize(rule.Subject)
	if err != nil {
		return RoutingRule{}, err
	}
	rule.Ingress = NormalizeTrafficIngressScopeUnvalidated(rule.Ingress)
	if rule.SourceScope != nil {
		expectedSubject, expectedIngress, projectionErr := RoutingSourceLegacyProjection(*rule.SourceScope, rule.Subject)
		if projectionErr != nil {
			return RoutingRule{}, projectionErr
		}
		if rule.SourceScope.Kind == RoutingSourceDevice || rule.SourceScope.Kind == RoutingSourceIP {
			rule.Ingress = TrafficIngressScope{}
		} else {
			if HasTrafficIngress(rule.Ingress) && !reflect.DeepEqual(rule.Ingress, expectedIngress) {
				return RoutingRule{}, fmt.Errorf("%w: typed source projection does not match source scope", ErrRoutingSourceScopeInvalid)
			}
			rule.Subject = expectedSubject
			rule.Ingress = expectedIngress
		}
		return rule, nil
	}
	if (rule.Subject.Mode == SubjectModeAll || rule.Subject.Mode == SubjectModeExcluded) && !HasTrafficIngress(rule.Ingress) {
		return RoutingRule{}, ErrRoutingExcludedRequiresIngress
	}
	if rule.Subject.Mode == SubjectModeSelected {
		// selected/source-only deliberately ignores ingress for matching. Do not
		// preserve an unused scope as part of its canonical execution identity.
		rule.Ingress = TrafficIngressScope{}
	}
	return rule, nil
}

func RoutingRuleMembers(rule RoutingRule) []accesscontrol.RuleMember {
	result := make([]accesscontrol.RuleMember, len(rule.Subject.Members))
	for index, member := range rule.Subject.Members {
		result[index] = accesscontrol.RuleMember{
			RuleID: rule.ID, TerminalID: member.TerminalID, Binding: member.Binding,
			AnchorMAC: member.AnchorMAC, PinnedIPv4: append([]string{}, member.PinnedIPv4...),
			PinnedIPv6: append([]string{}, member.PinnedIPv6...), LastIPv4: append([]string{}, member.LastIPv4...),
			LastIPv6: append([]string{}, member.LastIPv6...),
		}
	}
	return result
}

type RoutingRuleConflict struct {
	RuleAID string `json:"ruleAId"`
	RuleBID string `json:"ruleBId"`
	EgressA string `json:"egressAId"`
	EgressB string `json:"egressBId"`
	Kind    string `json:"kind"`
	Reason  string `json:"reason"`
	Unknown bool   `json:"indeterminate"`
}

func routingRuleActionSignature(rule RoutingRule) string {
	action := rule.EffectiveAction()
	if action == RuleActionEgress {
		return action + ":" + strings.TrimSpace(rule.EgressID)
	}
	return action
}

// RoutingRuleConflicts reports enabled rules with EQUAL priority whose source
// and IP/internet target projections overlap while their actions/egresses
// differ. Rules with distinct priorities resolve deterministically top-to-bottom
// (first match wins in both mangle and filter guard chains), just like an
// ordered traffic-rule table.
func RoutingRuleConflicts(rules []RoutingRule, targets map[string][]SourceRule, kinds map[string]string) []RoutingRuleConflict {
	ordered := append([]RoutingRule{}, rules...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Priority != ordered[j].Priority {
			return ordered[i].Priority < ordered[j].Priority
		}
		return ordered[i].ID < ordered[j].ID
	})
	result := make([]RoutingRuleConflict, 0)
	for leftIndex := 0; leftIndex < len(ordered); leftIndex++ {
		left := ordered[leftIndex]
		if !left.Enabled {
			continue
		}
		for rightIndex := leftIndex + 1; rightIndex < len(ordered); rightIndex++ {
			right := ordered[rightIndex]
			if !right.Enabled || routingRuleActionSignature(left) == routingRuleActionSignature(right) {
				continue
			}
			// Distinct priorities have an explicit top-to-bottom evaluation order.
			if left.Priority != right.Priority {
				continue
			}
			sourceOverlap, indeterminate := routingSourcesOverlap(left, right)
			if !sourceOverlap {
				if !indeterminate {
					continue
				}
				continue
			}
			if targetOverlap, targetKind := routingRuleTargetsOverlap(left, right, targets, kinds); targetOverlap {
				result = append(result, RoutingRuleConflict{RuleAID: left.ID, RuleBID: right.ID, EgressA: left.EgressID, EgressB: right.EgressID, Kind: targetKind, Reason: fmt.Sprintf("规则「%s」与规则「%s」的优先级相同（%d）且来源和目标存在重叠，但动作/出口不同；请调整规则先后顺序", displayName(left.Name, left.ID), displayName(right.Name, right.ID), left.Priority)})
			}
		}
	}
	return result
}

func routingRuleTargetsOverlap(left, right RoutingRule, targets map[string][]SourceRule, kinds map[string]string) (bool, string) {
	if left.IsInternetTarget() && right.IsInternetTarget() {
		return true, RuleTargetScopeInternet
	}
	if left.IsInternetTarget() || right.IsInternetTarget() {
		other := right
		if right.IsInternetTarget() {
			other = left
		}
		for _, targetID := range other.TargetListIDs {
			if kinds[targetID] != KindDomain {
				return true, firstNonEmptyString(kinds[targetID], RuleTargetScopeInternet)
			}
		}
		return false, ""
	}
	return routingTargetsOverlap(left.TargetListIDs, right.TargetListIDs, targets, kinds)
}

// RoutingRuleSubjectWarnings identifies selected-subject pairs for which the
// available terminal evidence cannot prove whether overlap exists.
func RoutingRuleSubjectWarnings(rules []RoutingRule) []RoutingRuleConflict {
	ordered := append([]RoutingRule{}, rules...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	result := make([]RoutingRuleConflict, 0)
	for leftIndex := 0; leftIndex < len(ordered); leftIndex++ {
		left := ordered[leftIndex]
		if !left.Enabled {
			continue
		}
		for rightIndex := leftIndex + 1; rightIndex < len(ordered); rightIndex++ {
			right := ordered[rightIndex]
			if !right.Enabled || routingRuleActionSignature(left) == routingRuleActionSignature(right) {
				continue
			}
			if left.Priority != right.Priority {
				continue
			}
			overlap, indeterminate := routingSourcesOverlap(left, right)
			if indeterminate && !overlap {
				kind := "subject"
				reason := fmt.Sprintf("规则「%s」与规则「%s」的终端地址证据不足，无法确定来源是否重叠", displayName(left.Name, left.ID), displayName(right.Name, right.ID))
				if routingSourceUsesInterfaceMatcher(left) || routingSourceUsesInterfaceMatcher(right) {
					kind = "source"
					reason = fmt.Sprintf("规则「%s」与规则「%s」的来源接口与地址/列表成员关系是否重叠，无法从规则数据证明", displayName(left.Name, left.ID), displayName(right.Name, right.ID))
				}
				result = append(result, RoutingRuleConflict{RuleAID: left.ID, RuleBID: right.ID, EgressA: left.EgressID, EgressB: right.EgressID, Kind: kind, Unknown: true, Reason: reason})
			}
		}
	}
	return result
}

type routingSourceOverlapKind string

const (
	routingSourceOverlapAddress   routingSourceOverlapKind = "address"
	routingSourceOverlapInterface routingSourceOverlapKind = "interface"
	routingSourceOverlapIngress   routingSourceOverlapKind = "legacy-ingress"
	routingSourceOverlapAll       routingSourceOverlapKind = "all"
)

type routingSourceDescriptor struct {
	kind      routingSourceOverlapKind
	name      string
	names     []string
	listNames []string
	subject   Subject
	ingress   TrafficIngressScope
}

func routingSourceDescriptorForRule(rule RoutingRule) routingSourceDescriptor {
	if rule.SourceScope != nil {
		scope, err := NormalizeRoutingSourceScope(rule.SourceScope)
		if err == nil {
			switch scope.Kind {
			case RoutingSourceDevice, RoutingSourceIP:
				return routingSourceDescriptor{kind: routingSourceOverlapAddress, subject: rule.Subject}
			case RoutingSourceInterface:
				return routingSourceDescriptor{kind: routingSourceOverlapInterface, names: scope.Interfaces, listNames: scope.InterfaceLists}
			case RoutingSourceInterfaceList:
				return routingSourceDescriptor{kind: routingSourceOverlapInterface, listNames: []string{scope.Name}, name: scope.Name}
			case RoutingSourceAll:
				return routingSourceDescriptor{kind: routingSourceOverlapAll}
			}
		}
		return routingSourceDescriptor{kind: routingSourceOverlapAddress, subject: rule.Subject}
	}
	if rule.Subject.Mode == SubjectModeSelected {
		return routingSourceDescriptor{kind: routingSourceOverlapAddress, subject: rule.Subject}
	}
	return routingSourceDescriptor{kind: routingSourceOverlapIngress, subject: rule.Subject, ingress: NormalizeTrafficIngressScopeUnvalidated(rule.Ingress)}
}

func routingSourceUsesInterfaceMatcher(rule RoutingRule) bool {
	descriptor := routingSourceDescriptorForRule(rule)
	return descriptor.kind == routingSourceOverlapInterface || descriptor.kind == routingSourceOverlapIngress
}

func routingSourcesOverlap(left, right RoutingRule) (overlap, indeterminate bool) {
	leftSource := routingSourceDescriptorForRule(left)
	rightSource := routingSourceDescriptorForRule(right)
	if leftSource.kind == routingSourceOverlapAll || rightSource.kind == routingSourceOverlapAll {
		return true, false
	}
	if leftSource.kind == routingSourceOverlapAddress && rightSource.kind == routingSourceOverlapAddress {
		return SubjectsOverlap(leftSource.subject, rightSource.subject)
	}
	if leftSource.kind == routingSourceOverlapInterface && rightSource.kind == routingSourceOverlapInterface {
		if routingSourceNamesIntersect(leftSource.names, rightSource.names) || routingSourceNamesIntersect(leftSource.listNames, rightSource.listNames) {
			return true, false
		}
		// An interface list may still contain the other side's interfaces;
		// membership is live RouterOS state and stays a warning boundary.
		if len(leftSource.listNames) > 0 || len(rightSource.listNames) > 0 {
			return false, true
		}
		return false, false
	}
	if leftSource.kind == routingSourceOverlapIngress && rightSource.kind == routingSourceOverlapIngress {
		return SubjectsOverlap(leftSource.subject, rightSource.subject)
	}
	if leftSource.kind == routingSourceOverlapIngress {
		return routingLegacyIngressMatchesDirect(leftSource.ingress, rightSource)
	}
	if rightSource.kind == routingSourceOverlapIngress {
		return routingLegacyIngressMatchesDirect(rightSource.ingress, leftSource)
	}
	// An interface selector versus an address selector, or an interface
	// versus a list, requires live topology/membership knowledge. It is a
	// warning boundary, never a guessed blocker.
	return false, true
}

func routingLegacyIngressMatchesDirect(ingress TrafficIngressScope, direct routingSourceDescriptor) (bool, bool) {
	switch direct.kind {
	case routingSourceOverlapInterface:
		for _, name := range ingress.Interfaces {
			if slices.Contains(direct.names, name) {
				return true, false
			}
		}
		for _, name := range ingress.InterfaceLists {
			if slices.Contains(direct.listNames, name) {
				return true, false
			}
		}
		return false, true
	default:
		return false, true
	}
}

func routingSourceNamesIntersect(left, right []string) bool {
	for _, name := range left {
		if slices.Contains(right, name) {
			return true
		}
	}
	return false
}

func SubjectsOverlap(left, right Subject) (overlap, indeterminate bool) {
	left, leftErr := subject.Normalize(left)
	right, rightErr := subject.Normalize(right)
	if leftErr != nil || rightErr != nil {
		return false, true
	}
	if left.Mode == subject.ModeAll || right.Mode == subject.ModeAll {
		return true, false
	}
	// An excluded subject is the ingress scope minus a set of addresses. The
	// compiler cannot prove that its complement is empty from the stored
	// address evidence, so cross-egress comparisons remain conservative.
	if left.Mode == subject.ModeExcluded || right.Mode == subject.ModeExcluded {
		return true, false
	}
	for _, leftPrefix := range left.Prefixes {
		for _, rightPrefix := range right.Prefixes {
			if subject.PrefixesOverlap(leftPrefix, rightPrefix) {
				return true, false
			}
		}
	}
	leftMembers := make(map[string]SubjectMember, len(left.Members))
	for _, member := range left.Members {
		leftMembers[member.TerminalID] = member
	}
	for _, rightMember := range right.Members {
		if _, ok := leftMembers[rightMember.TerminalID]; ok {
			return true, false
		}
	}
	leftAddresses, leftUnknown := subjectMemberAddresses(left.Members)
	rightAddresses, rightUnknown := subjectMemberAddresses(right.Members)
	for address := range leftAddresses {
		if rightAddresses[address] {
			return true, false
		}
	}
	for _, prefix := range left.Prefixes {
		for address := range rightAddresses {
			if prefixContains(prefix, address) {
				return true, false
			}
		}
	}
	for _, prefix := range right.Prefixes {
		for address := range leftAddresses {
			if prefixContains(prefix, address) {
				return true, false
			}
		}
	}
	return false, leftUnknown || rightUnknown
}

func subjectMemberAddresses(members []SubjectMember) (map[string]bool, bool) {
	result := make(map[string]bool)
	unknown := false
	for _, member := range members {
		addresses := append(append([]string{}, member.PinnedIPv4...), member.PinnedIPv6...)
		if member.Binding == subject.BindingAuto {
			addresses = append(append([]string{}, member.LastIPv4...), member.LastIPv6...)
		}
		if len(addresses) == 0 {
			unknown = true
		}
		for _, address := range addresses {
			result[strings.TrimSpace(address)] = true
		}
	}
	return result, unknown
}

func prefixContains(prefix, address string) bool {
	parsedPrefix, errPrefix := netip.ParsePrefix(strings.TrimSpace(prefix))
	parsedAddress, errAddress := netip.ParseAddr(strings.TrimSpace(address))
	return errPrefix == nil && errAddress == nil && parsedPrefix.Contains(parsedAddress)
}

func routingTargetsOverlap(leftIDs, rightIDs []string, targets map[string][]SourceRule, kinds map[string]string) (bool, string) {
	for _, leftID := range leftIDs {
		for _, rightID := range rightIDs {
			if leftID == rightID {
				// Two rules sharing a domain TargetList across different Egresses
				// produce two physical DNS projections whose overlap is resolved
				// by projection priority, not by this logical conflict.
				if kinds[leftID] == KindDomain {
					continue
				}
				return true, firstNonEmptyString(kinds[leftID], "target")
			}
			if kinds[leftID] != "" && kinds[rightID] != "" && kinds[leftID] != kinds[rightID] {
				continue
			}
			// Domain-content overlap between distinct target lists is resolved by
			// the DNS projection priority model, not this logical conflict check.
			// Unmaterialized lists (empty rules) keep the conservative same-ID
			// style conflict signal only when both sides are actually IP content.
			if targetIPRulesOverlap(targets[leftID], targets[rightID]) {
				return true, KindIP
			}
		}
	}
	return false, ""
}

func targetIPRulesOverlap(left, right []SourceRule) bool {
	for _, leftRule := range left {
		if !isIPRule(leftRule.RuleType) {
			continue
		}
		for _, rightRule := range right {
			if !isIPRule(rightRule.RuleType) {
				continue
			}
			leftPrefix, leftErr := targetRulePrefix(leftRule.Domain)
			rightPrefix, rightErr := targetRulePrefix(rightRule.Domain)
			if leftErr == nil && rightErr == nil && leftPrefix.Addr().Is4() == rightPrefix.Addr().Is4() && leftPrefix.Overlaps(rightPrefix) {
				return true
			}
		}
	}
	return false
}

func targetRuleSetsOverlap(left, right []SourceRule, kind string) bool {
	for _, leftRule := range left {
		for _, rightRule := range right {
			if kind == KindIP || (kind == "" && isIPRule(leftRule.RuleType) && isIPRule(rightRule.RuleType)) {
				leftPrefix, leftErr := targetRulePrefix(leftRule.Domain)
				rightPrefix, rightErr := targetRulePrefix(rightRule.Domain)
				if leftErr == nil && rightErr == nil && leftPrefix.Addr().Is4() == rightPrefix.Addr().Is4() && leftPrefix.Overlaps(rightPrefix) {
					return true
				}
				continue
			}
			if kind == KindDomain || (kind == "" && isDomainRule(leftRule.RuleType) && isDomainRule(rightRule.RuleType)) {
				if domainRulesOverlap(leftRule, rightRule) {
					return true
				}
			}
		}
	}
	return false
}

func targetRulePrefix(value string) (netip.Prefix, error) {
	value = strings.TrimSpace(value)
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return prefix.Masked(), nil
	}
	address, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Prefix{}, err
	}
	if address.Zone() != "" {
		return netip.Prefix{}, errors.New("zoned target address is not a prefix")
	}
	bits := 128
	if address.Is4() {
		bits = 32
	}
	return netip.PrefixFrom(address, bits), nil
}

func domainRulesOverlap(left, right SourceRule) bool {
	leftDomain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(left.Domain)), ".")
	rightDomain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(right.Domain)), ".")
	if leftDomain == "" || rightDomain == "" {
		return false
	}
	leftSuffix := left.RuleType == "DOMAIN-SUFFIX"
	rightSuffix := right.RuleType == "DOMAIN-SUFFIX"
	switch {
	case !leftSuffix && !rightSuffix:
		return leftDomain == rightDomain
	case leftSuffix && rightSuffix:
		return leftDomain == rightDomain || strings.HasSuffix(leftDomain, "."+rightDomain) || strings.HasSuffix(rightDomain, "."+leftDomain)
	case leftSuffix:
		return rightDomain == leftDomain || strings.HasSuffix(rightDomain, "."+leftDomain)
	default:
		return leftDomain == rightDomain || strings.HasSuffix(leftDomain, "."+rightDomain)
	}
}

func isIPRule(ruleType string) bool {
	return ruleType == "IP-CIDR" || ruleType == "IP-CIDR6"
}

func isDomainRule(ruleType string) bool {
	return ruleType == "DOMAIN" || ruleType == "DOMAIN-SUFFIX"
}

func isKeywordRule(ruleType string) bool {
	return ruleType == "DOMAIN-KEYWORD"
}

// routingDomainProjection is one physical RouterOS DNS/address-list projection
// keyed by (egressID, targetListID). Several RoutingRules may share it, so the
// projection carries the active-consumer set and the effective DNS priority
// (the smallest, i.e. highest, Priority among active consumers) instead of a
// single arbitrary rule reference. An active DNS consumer is an enabled rule on
// an enabled, non-pending-deletion Egress: only those projections materialize a
// live `disabled=no` RouterOS DNS Static, so only they may arbitrate device DNS
// conflicts. Disabled rules and rules on a disabled/missing Egress still keep a
// deterministic ordering priority but never shadow, warn, block, or become a
// winner/loser.
type routingDomainProjection struct {
	egressID        string
	targetID        string
	ruleID          string
	ruleName        string
	priority        int
	consumerRuleIDs map[string]bool
	activeConsumers map[string]bool
	rules           []SourceRule
}

const projectionPriorityUnset = 1 << 30

// DomainProjectionResolution is one outcome of device-global DNS conflict
// arbitration between two physical domain projections.
type DomainProjectionResolution struct {
	Severity string `json:"severity"` // "warning" or "blocker"
	Code     string `json:"code"`
	Reason   string `json:"reason"`
	RuleAID  string `json:"ruleAId"`
	RuleBID  string `json:"ruleBId"`
	EgressA  string `json:"egressAId"`
	EgressB  string `json:"egressBId"`
}

// DomainProjectionResolutions implements the device-global priority semantics
// for overlapping domain content. RouterOS DNS Static is ordered first-match
// and device-global, so RoutingRule subjects cannot create per-client DNS
// contexts; rule Priority decides the winner among ACTIVE projections only:
//
//	same physical projection            → one projection, no comparison
//	projections sharing an active rule  → intra-rule OR of TargetLists; the
//	                                      desired-state build later merges the
//	                                      duplicate DNS Static entries this OR
//	                                      produces (RouterOS refuses to enable
//	                                      two entries with the same identity)
//	projection without an active consumer → kept out of arbitration entirely
//	overlap, different effective Priority
//	                       → warning; the higher-priority projection is ordered
//		                      first and wins only the overlap; the loser keeps its
//		                      non-overlapping domain space via first-match
//	overlap, equal effective Priority  → blocker (no deterministic winner)
func DomainProjectionResolutions(rules []RoutingRule, targets map[string][]SourceRule, kinds map[string]string, egresses map[string]Egress) []DomainProjectionResolution {
	projections := routingDomainProjections(rules, targets, kinds, egresses)
	result := make([]DomainProjectionResolution, 0)
	for leftIndex := 0; leftIndex < len(projections); leftIndex++ {
		left := projections[leftIndex]
		if len(left.activeConsumers) == 0 {
			continue
		}
		for rightIndex := leftIndex + 1; rightIndex < len(projections); rightIndex++ {
			right := projections[rightIndex]
			if len(right.activeConsumers) == 0 || projectionsShareActiveRule(left, right) {
				continue
			}
			overlaps := domainProjectionOverlaps(left.rules, right.rules)
			if len(overlaps) == 0 {
				continue
			}
			winner, loser := left, right
			if left.priority > right.priority {
				winner, loser = right, left
			}
			if left.priority == right.priority {
				result = append(result, DomainProjectionResolution{
					Severity: "blocker", Code: "domain_projection_context_ambiguous",
					RuleAID: left.ruleID, RuleBID: right.ruleID, EgressA: left.egressID, EgressB: right.egressID,
					Reason: fmt.Sprintf(
						"域名冲突无法自动裁决：%s。策略「%s」与策略「%s」的优先级均为 %d，无法确定唯一的 DNS 解析出口。请修改其中一条策略的优先级（数值更小者优先）后重试。",
						domainOverlapPhrase(overlaps), displayName(left.ruleName, left.ruleID), displayName(right.ruleName, right.ruleID), left.priority),
				})
				continue
			}
			result = append(result, DomainProjectionResolution{
				Severity: "warning", Code: "domain_projection_priority_shadowed",
				RuleAID: winner.ruleID, RuleBID: loser.ruleID, EgressA: winner.egressID, EgressB: loser.egressID,
				Reason: fmt.Sprintf(
					"域名冲突已按优先级处理：%s。策略「%s」（优先级 %d）优先于策略「%s」（优先级 %d），重叠域名将按「%s」执行；「%s」中的重叠部分在本设备上不会生效，其余不重叠域名不受影响。",
					domainOverlapPhrase(overlaps),
					displayName(winner.ruleName, winner.ruleID), winner.priority,
					displayName(loser.ruleName, loser.ruleID), loser.priority,
					displayName(winner.ruleName, winner.ruleID),
					displayName(loser.ruleName, loser.ruleID)),
			})
		}
	}
	return result
}

// DomainProjectionPriorities maps "egressID\x00targetListID" to the effective
// DNS projection priority used to order managed RouterOS DNS Static entries.
// Projections with no active consumer fall back to the highest priority among
// their inactive consumers so ordering stays deterministic while the
// projection is still kept out of active conflict arbitration.
func DomainProjectionPriorities(rules []RoutingRule, kinds map[string]string, egresses map[string]Egress) map[string]int {
	projections := routingDomainProjections(rules, nil, kinds, egresses)
	result := make(map[string]int, len(projections))
	for _, projection := range projections {
		result[projection.egressID+"\x00"+projection.targetID] = projection.priority
	}
	return result
}

func projectionsShareActiveRule(left, right routingDomainProjection) bool {
	for ruleID := range left.activeConsumers {
		if right.activeConsumers[ruleID] {
			return true
		}
	}
	return false
}

func displayName(name, fallback string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	return fallback
}

func domainOverlapPhrase(overlaps [][2]SourceRule) string {
	const maxListed = 3
	parts := make([]string, 0, min(len(overlaps), maxListed))
	for _, pair := range overlaps[:min(len(overlaps), maxListed)] {
		parts = append(parts, fmt.Sprintf("%s 与 %s 存在重叠", domainMatcherLabel(pair[0]), domainMatcherLabel(pair[1])))
	}
	if len(overlaps) > maxListed {
		parts = append(parts, fmt.Sprintf("等 %d 处重叠", len(overlaps)))
	}
	return strings.Join(parts, "；")
}

func domainMatcherLabel(rule SourceRule) string {
	if rule.RuleType == "DOMAIN-SUFFIX" {
		return rule.Domain + "（含子域）"
	}
	return rule.Domain
}

func routingDomainProjections(rules []RoutingRule, targets map[string][]SourceRule, kinds map[string]string, egresses map[string]Egress) []routingDomainProjection {
	ordered := append([]RoutingRule{}, rules...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Priority != ordered[j].Priority {
			return ordered[i].Priority < ordered[j].Priority
		}
		return ordered[i].ID < ordered[j].ID
	})
	// Determine whether each domain target is already owned by an active egress
	// rule; block/direct rules reuse that egress's clean DNS projection instead
	// of competing with it.
	targetHasActiveEgress := make(map[string]bool)
	for _, rule := range ordered {
		if !rule.Enabled || !rule.UsesEgress() || rule.IsInternetTarget() {
			continue
		}
		egress, egressKnown := egresses[rule.EgressID]
		if egressKnown && !egress.PendingDeletion && egress.Enabled {
			for _, targetID := range sortedUniqueProjectionIDs(rule.TargetListIDs) {
				if kinds[targetID] == "" || kinds[targetID] == KindDomain {
					targetHasActiveEgress[targetID] = true
				}
			}
		}
	}
	byKey := make(map[string]*routingDomainProjection)
	for _, rule := range ordered {
		if rule.IsInternetTarget() {
			continue
		}
		egressID := rule.EgressID
		activeConsumer := false
		if rule.UsesEgress() {
			egress, egressKnown := egresses[rule.EgressID]
			if egressKnown && egress.PendingDeletion {
				continue
			}
			activeConsumer = rule.Enabled && egressKnown && egress.Enabled
		} else {
			egressID = sharedTargetOwnerEgressID
			activeConsumer = rule.Enabled
		}
		for _, targetID := range sortedUniqueProjectionIDs(rule.TargetListIDs) {
			if kinds[targetID] != "" && kinds[targetID] != KindDomain {
				continue
			}
			if !rule.UsesEgress() && targetHasActiveEgress[targetID] {
				// Block/direct rules share the egress DNS projection for this
				// target list; they never create a competing DNS Static entry.
				continue
			}
			key := egressID + "\x00" + targetID
			projection := byKey[key]
			if projection == nil {
				projection = &routingDomainProjection{
					egressID: egressID, targetID: targetID,
					priority: projectionPriorityUnset, consumerRuleIDs: map[string]bool{}, activeConsumers: map[string]bool{},
					rules: domainDomainRules(targets[targetID]),
				}
				byKey[key] = projection
			}
			projection.consumerRuleIDs[rule.ID] = true
			if !activeConsumer {
				continue
			}
			projection.activeConsumers[rule.ID] = true
			if projection.ruleID == "" || rule.Priority < projection.priority {
				projection.ruleID, projection.ruleName, projection.priority = rule.ID, rule.Name, rule.Priority
			}
		}
	}
	result := make([]routingDomainProjection, 0, len(byKey))
	for _, projection := range byKey {
		if projection.priority == projectionPriorityUnset {
			for _, rule := range ordered {
				ruleEgress := rule.EgressID
				if !rule.UsesEgress() {
					ruleEgress = sharedTargetOwnerEgressID
				}
				if ruleEgress != projection.egressID || !projection.consumerRuleIDs[rule.ID] {
					continue
				}
				if rule.Priority < projection.priority {
					projection.priority = rule.Priority
					if projection.ruleID == "" {
						projection.ruleID, projection.ruleName = rule.ID, rule.Name
					}
				}
			}
		}
		result = append(result, *projection)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].egressID != result[j].egressID {
			return result[i].egressID < result[j].egressID
		}
		return result[i].targetID < result[j].targetID
	})
	return result
}

// domainProjectionOverlaps returns every overlapping matcher pair between two
// projections in deterministic (left rule, right rule) order. Overlap is
// detected on the DOMAIN / DOMAIN-SUFFIX match space only; the winner keeps the
// shared space and the loser keeps its non-overlapping space through RouterOS
// DNS Static ordered first-match, so no domain-set subtraction is needed.
func domainProjectionOverlaps(left, right []SourceRule) [][2]SourceRule {
	result := make([][2]SourceRule, 0)
	for _, leftRule := range left {
		for _, rightRule := range right {
			if domainRulesOverlap(leftRule, rightRule) {
				result = append(result, [2]SourceRule{leftRule, rightRule})
			}
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i][0].Domain != result[j][0].Domain {
			return result[i][0].Domain < result[j][0].Domain
		}
		return result[i][1].Domain < result[j][1].Domain
	})
	return result
}
