package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/policyv2"
	"rosboard/internal/subject"
)

func (s *Server) servePolicyRoutingRules(writer http.ResponseWriter, request *http.Request, parts []string) {
	switch len(parts) {
	case 1:
		switch request.Method {
		case http.MethodGet:
			s.listPolicyRoutingRules(writer, request)
		case http.MethodPost:
			s.savePolicyRoutingRule(writer, request, "")
		default:
			writePolicyJson(writer, http.StatusMethodNotAllowed, map[string]any{"error": "不支持的请求方法"})
		}
	case 2:
		if parts[1] == "reorder" {
			if request.Method != http.MethodPost {
				writePolicyJson(writer, http.StatusMethodNotAllowed, map[string]any{"error": "不支持的请求方法"})
				return
			}
			s.reorderPolicyRoutingRules(writer, request)
			return
		}
		switch request.Method {
		case http.MethodGet:
			s.getPolicyRoutingRule(writer, request, parts[1])
		case http.MethodPut:
			s.savePolicyRoutingRule(writer, request, parts[1])
		case http.MethodDelete:
			s.deletePolicyRoutingRule(writer, request, parts[1])
		default:
			writePolicyJson(writer, http.StatusMethodNotAllowed, map[string]any{"error": "不支持的请求方法"})
		}
	default:
		writePolicyJson(writer, http.StatusNotFound, map[string]any{"error": "资源不存在"})
	}
}

func (s *Server) listPolicyRoutingRules(writer http.ResponseWriter, request *http.Request) {
	device, ok := s.resolvePolicyDevice(writer, request)
	if !ok {
		return
	}
	_ = device.repository.EnsureUnifiedTrafficRulesMigrated(request.Context())
	rules, err := device.repository.ListRoutingRules(request.Context())
	if err != nil {
		writePolicyJson(writer, http.StatusServiceUnavailable, map[string]any{"code": "routing_rules_unavailable", "error": err.Error()})
		return
	}
	writePolicyJson(writer, http.StatusOK, map[string]any{"rules": rules})
}

type routingRuleSavePayload struct {
	policyv2.RoutingRule
	DeferApply               bool                `json:"deferApply"`
	InternetEgresses         map[string][]string `json:"internetEgresses,omitempty"`
	includeKeywordDomainsSet bool
}

func (payload *routingRuleSavePayload) UnmarshalJSON(data []byte) error {
	type alias routingRuleSavePayload
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*payload = routingRuleSavePayload(decoded)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	_, payload.includeKeywordDomainsSet = fields["includeKeywordDomains"]
	return nil
}

type routingRuleSubjectError struct {
	code    string
	message string
}

func (e *routingRuleSubjectError) Error() string { return e.message }

func (s *Server) canonicalizeRoutingRuleSubject(ctx context.Context, device policyDeviceContext, rule policyv2.RoutingRule) (policyv2.RoutingRule, error) {
	if rule.Subject.Mode == policyv2.SubjectModeAll {
		return rule, nil
	}

	terminals := s.accessTerminals(device.device.ID)
	var existing *policyv2.RoutingRule
	if strings.TrimSpace(rule.ID) != "" {
		current, err := device.repository.GetRoutingRule(ctx, rule.ID)
		switch {
		case err == nil:
			existing = &current
		case !errors.Is(err, policyv2.ErrRoutingRuleNotFound):
			return policyv2.RoutingRule{}, err
		}
	}

	members := append([]policyv2.SubjectMember(nil), rule.Subject.Members...)
	for index := range members {
		member := &members[index]
		member.TerminalID = strings.TrimSpace(member.TerminalID)
		member.Binding = strings.TrimSpace(member.Binding)
		previous, hadPrevious := routingRuleSubjectMember(existing, member.TerminalID)
		terminal, found := accessTerminalByID(terminals, member.TerminalID)
		if !found {
			if member.Binding == subject.BindingAuto && hadPrevious && previous.Binding == subject.BindingAuto && previous.AnchorMAC != "" {
				// Preserve trusted anchor and last projection when an existing auto-follow
				// terminal is temporarily absent during rule edits (e.g. schedule update).
				member.AnchorMAC = previous.AnchorMAC
				member.PinnedIPv4, member.PinnedIPv6 = []string{}, []string{}
				member.LastIPv4 = append([]string{}, previous.LastIPv4...)
				member.LastIPv6 = append([]string{}, previous.LastIPv6...)
				continue
			}
			if member.Binding == subject.BindingFixed && hadPrevious && previous.Binding == subject.BindingFixed {
				pinnedIPv4, err := subject.NormalizeAddresses(member.PinnedIPv4, true)
				if err != nil {
					return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "invalid_pinned_address", message: err.Error()}
				}
				pinnedIPv6, err := subject.NormalizeAddresses(member.PinnedIPv6, false)
				if err != nil {
					return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "invalid_pinned_address", message: err.Error()}
				}
				if sameAccessAddresses(pinnedIPv4, previous.PinnedIPv4) && sameAccessAddresses(pinnedIPv6, previous.PinnedIPv6) {
					member.PinnedIPv4, member.PinnedIPv6 = pinnedIPv4, pinnedIPv6
					member.AnchorMAC = ""
					continue
				}
			}
			return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "terminal_unavailable", message: "设备当前不在监控快照中，无法确认其可用 IP 地址；请等待设备上线后重试"}
		}
		ipv4, ipv6 := policyv2.RoutingUsableTerminalAddresses(terminal)
		switch member.Binding {
		case subject.BindingAuto:
			anchor := ""
			if accesscontrol.IsReliableMAC(terminal.MACAddress) {
				anchor, _ = accesscontrol.NormalizeMAC(terminal.MACAddress)
			}
			if anchor != "" {
				if hadPrevious && previous.Binding == subject.BindingAuto && previous.AnchorMAC != "" && anchor != previous.AnchorMAC {
					return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "terminal_identity_changed", message: "自动跟随设备的身份已变化，请重新确认终端后再保存"}
				}
				if len(ipv4)+len(ipv6) == 0 && (!hadPrevious || previous.Binding != subject.BindingAuto || previous.AnchorMAC != anchor) {
					return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "terminal_no_address", message: "该设备当前没有可用 IP 地址，无法作为策略来源；请使用手动地址/CIDR或等待设备上线"}
				}
				member.AnchorMAC = anchor
				member.PinnedIPv4, member.PinnedIPv6 = []string{}, []string{}
				if hadPrevious && previous.Binding == subject.BindingAuto && previous.AnchorMAC == anchor {
					member.LastIPv4 = append([]string{}, previous.LastIPv4...)
					member.LastIPv6 = append([]string{}, previous.LastIPv6...)
				}
				continue
			}
			if hadPrevious && previous.Binding == subject.BindingAuto && previous.AnchorMAC != "" {
				member.AnchorMAC = previous.AnchorMAC
				member.PinnedIPv4, member.PinnedIPv6 = []string{}, []string{}
				member.LastIPv4 = append([]string{}, previous.LastIPv4...)
				member.LastIPv6 = append([]string{}, previous.LastIPv6...)
				continue
			}
			if len(ipv4)+len(ipv6) == 0 {
				return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "terminal_no_address", message: "该设备当前没有可用 IP 地址，无法作为策略来源；请使用手动地址/CIDR或等待设备上线"}
			}
			member.Binding = subject.BindingFixed
			member.AnchorMAC = ""
			member.PinnedIPv4 = append([]string{}, ipv4...)
			member.PinnedIPv6 = append([]string{}, ipv6...)
			member.LastIPv4, member.LastIPv6 = []string{}, []string{}
		case subject.BindingFixed:
			pinnedIPv4, err := subject.NormalizeAddresses(member.PinnedIPv4, true)
			if err != nil {
				return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "invalid_pinned_address", message: err.Error()}
			}
			pinnedIPv6, err := subject.NormalizeAddresses(member.PinnedIPv6, false)
			if err != nil {
				return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "invalid_pinned_address", message: err.Error()}
			}
			member.PinnedIPv4, member.PinnedIPv6 = pinnedIPv4, pinnedIPv6
			member.AnchorMAC = ""
			unchangedFixed := hadPrevious && previous.Binding == subject.BindingFixed &&
				sameAccessAddresses(pinnedIPv4, previous.PinnedIPv4) && sameAccessAddresses(pinnedIPv6, previous.PinnedIPv6)
			if !unchangedFixed {
				if len(ipv4)+len(ipv6) == 0 {
					return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "terminal_no_address", message: "该设备当前没有可用 IP 地址，无法作为策略来源；请使用手动地址/CIDR或等待设备上线"}
				}
				observed := terminal
				observed.IPv4, observed.IPv6 = ipv4, ipv6
				if err := validatePinnedAddresses(accesscontrol.RuleMember{PinnedIPv4: pinnedIPv4, PinnedIPv6: pinnedIPv6}, observed); err != nil {
					return policyv2.RoutingRule{}, &routingRuleSubjectError{code: "invalid_pinned_address", message: err.Error()}
				}
			}
		}
	}
	rule.Subject.Members = members
	return rule, nil
}

func routingRuleSubjectMember(rule *policyv2.RoutingRule, terminalID string) (policyv2.SubjectMember, bool) {
	if rule == nil {
		return policyv2.SubjectMember{}, false
	}
	for _, member := range rule.Subject.Members {
		if member.TerminalID == terminalID {
			return member, true
		}
	}
	return policyv2.SubjectMember{}, false
}

func (s *Server) getPolicyRoutingRule(writer http.ResponseWriter, request *http.Request, id string) {
	device, ok := s.resolvePolicyDevice(writer, request)
	if !ok {
		return
	}
	rule, err := device.repository.GetRoutingRule(request.Context(), id)
	if errors.Is(err, policyv2.ErrRoutingRuleNotFound) {
		writePolicyJson(writer, http.StatusNotFound, map[string]any{"code": "routing_rule_not_found", "error": "策略路由规则不存在"})
		return
	}
	if err != nil {
		writePolicyJson(writer, http.StatusServiceUnavailable, map[string]any{"code": "routing_rule_unavailable", "error": err.Error()})
		return
	}
	writePolicyJson(writer, http.StatusOK, rule)
}

func (s *Server) savePolicyRoutingRule(writer http.ResponseWriter, request *http.Request, pathID string) {
	device, ok := s.resolvePolicyDevice(writer, request)
	if !ok {
		return
	}
	if !s.requirePolicyWriteAccess(writer, request, device.device) {
		return
	}
	_ = device.repository.EnsureUnifiedTrafficRulesMigrated(request.Context())
	var payload routingRuleSavePayload
	if err := decodeJSONBody(writer, request, &payload); err != nil {
		return
	}
	if pathID != "" {
		payload.RoutingRule.ID = pathID
	}
	if payload.RoutingRule.ID == "" {
		payload.RoutingRule.ID = uuid.NewString()
	}
	if !payload.RoutingRule.UsesEgress() {
		payload.RoutingRule.EgressID = ""
	}
	if payload.RoutingRule.IsInternetTarget() {
		payload.RoutingRule.TargetListIDs = nil
	}
	canonicalSourceCompatibilityWrite := false
	if current, currentErr := device.repository.GetRoutingRule(request.Context(), payload.RoutingRule.ID); currentErr == nil {
		canonicalSourceCompatibilityWrite = payload.RoutingRule.SourceScope == nil && current.SourceScope != nil
		if !payload.includeKeywordDomainsSet {
			payload.RoutingRule.IncludeKeywordDomains = current.IncludeKeywordDomains
		}
	} else if !errors.Is(currentErr, policyv2.ErrRoutingRuleNotFound) {
		writeRoutingRuleSaveError(writer, currentErr)
		return
	}
	if policyv2.RoutingSourceUsesSubjectPayload(payload.RoutingRule.SourceScope) && !canonicalSourceCompatibilityWrite {
		canonical, err := s.canonicalizeRoutingRuleSubject(request.Context(), device, payload.RoutingRule)
		if err != nil {
			writeRoutingRuleSaveError(writer, err)
			return
		}
		payload.RoutingRule = canonical
	}
	release, acquired := s.acquireRoutingRuleWrite(writer, device.device.ID)
	if !acquired {
		return
	}
	rule, err := device.repository.SaveRoutingRule(request.Context(), payload.RoutingRule)
	release()
	if err != nil {
		writeRoutingRuleSaveError(writer, err)
		return
	}
	if !payload.DeferApply && s.policy != nil && s.policy.ApplierFor(device.device.ID) != nil {
		plan, planErr := s.policy.GeneratePlanWithOptions(request.Context(), device.device.ID, "routing-rule-save", policyv2.PlanOptions{InternetEgresses: payload.InternetEgresses})
		if planErr != nil {
			status, code := policyPlanApplyError(planErr)
			writePolicyJson(writer, status, map[string]any{"code": code, "error": planErr.Error(), "rule": rule, "desiredSaved": true})
			return
		}
		if len(plan.Plan.Blockers) > 0 {
			blockedErr := accessPlanBlockedError{blockers: plan.Plan.Blockers, candidates: plan.Plan.InternetEgressCandidates}
			status, code := accessRulePlanApplyError(blockedErr)
			writePolicyJson(writer, status, accessPlanErrorPayload(blockedErr, map[string]any{"code": code, "error": blockedErr.Error(), "rule": rule, "desiredSaved": true}))
			return
		}
		job, applyErr := s.policy.ApplyPlanWithHash(request.Context(), device.device.ID, plan.PlanID, plan.PlanHash)
		if applyErr != nil {
			status, code := policyPlanApplyError(applyErr)
			// Desired state was already committed; the UI must distinguish
			// this from a rejected save and offer a plan/apply recovery path.
			writePolicyJson(writer, status, map[string]any{"code": code, "error": applyErr.Error(), "rule": rule, "desiredSaved": true})
			return
		}
		writePolicyJson(writer, http.StatusAccepted, map[string]any{"rule": rule, "job": job, "jobId": job.ID})
		return
	}
	writePolicyJson(writer, http.StatusOK, rule)
}

func (s *Server) reorderPolicyRoutingRules(writer http.ResponseWriter, request *http.Request) {
	device, ok := s.resolvePolicyDevice(writer, request)
	if !ok {
		return
	}
	if !s.requirePolicyWriteAccess(writer, request, device.device) {
		return
	}
	_ = device.repository.EnsureUnifiedTrafficRulesMigrated(request.Context())
	var payload struct {
		RuleOrder        []string            `json:"ruleOrder"`
		DeferApply       bool                `json:"deferApply"`
		InternetEgresses map[string][]string `json:"internetEgresses,omitempty"`
	}
	if err := decodeJSONBody(writer, request, &payload); err != nil {
		return
	}
	if len(payload.RuleOrder) == 0 {
		writePolicyJson(writer, http.StatusBadRequest, map[string]any{"code": "invalid_rule_order", "error": "请提供有效的规则顺序列表"})
		return
	}
	release, acquired := s.acquireRoutingRuleWrite(writer, device.device.ID)
	if !acquired {
		return
	}
	rules, err := device.repository.ReorderRoutingRules(request.Context(), payload.RuleOrder)
	release()
	if err != nil {
		writeRoutingRuleSaveError(writer, err)
		return
	}
	if !payload.DeferApply && s.policy != nil && s.policy.ApplierFor(device.device.ID) != nil {
		plan, planErr := s.policy.GeneratePlanWithOptions(request.Context(), device.device.ID, "routing-rule-reorder", policyv2.PlanOptions{InternetEgresses: payload.InternetEgresses})
		if planErr != nil {
			status, code := policyPlanApplyError(planErr)
			writePolicyJson(writer, status, map[string]any{"code": code, "error": planErr.Error(), "rules": rules, "desiredSaved": true})
			return
		}
		if len(plan.Plan.Blockers) > 0 {
			blockedErr := accessPlanBlockedError{blockers: plan.Plan.Blockers, candidates: plan.Plan.InternetEgressCandidates}
			status, code := accessRulePlanApplyError(blockedErr)
			writePolicyJson(writer, status, accessPlanErrorPayload(blockedErr, map[string]any{"code": code, "error": blockedErr.Error(), "rules": rules, "desiredSaved": true}))
			return
		}
		job, applyErr := s.policy.ApplyPlanWithHash(request.Context(), device.device.ID, plan.PlanID, plan.PlanHash)
		if applyErr != nil {
			status, code := policyPlanApplyError(applyErr)
			writePolicyJson(writer, status, map[string]any{"code": code, "error": applyErr.Error(), "rules": rules, "desiredSaved": true})
			return
		}
		writePolicyJson(writer, http.StatusAccepted, map[string]any{"rules": rules, "job": job, "jobId": job.ID})
		return
	}
	writePolicyJson(writer, http.StatusOK, map[string]any{"rules": rules})
}

func (s *Server) deletePolicyRoutingRule(writer http.ResponseWriter, request *http.Request, id string) {
	device, ok := s.resolvePolicyDevice(writer, request)
	if !ok {
		return
	}
	if !s.requirePolicyWriteAccess(writer, request, device.device) {
		return
	}
	_ = device.repository.EnsureUnifiedTrafficRulesMigrated(request.Context())
	revision := queryRevision(request)
	if revision < 0 {
		writePolicyJson(writer, http.StatusBadRequest, map[string]any{"code": "invalid_revision", "error": "revision 参数必须是非负数"})
		return
	}
	release, acquired := s.acquireRoutingRuleWrite(writer, device.device.ID)
	if !acquired {
		return
	}
	deleteErr := device.repository.DeleteRoutingRule(request.Context(), id, revision)
	release()
	if err := deleteErr; err != nil {
		if errors.Is(err, policyv2.ErrRoutingRuleNotFound) {
			writePolicyJson(writer, http.StatusNotFound, map[string]any{"code": "routing_rule_not_found", "error": "策略路由规则不存在"})
			return
		}
		if errors.Is(err, policyv2.ErrRevisionStale) {
			writePolicyJson(writer, http.StatusConflict, map[string]any{"code": "revision_stale", "error": err.Error()})
			return
		}
		writePolicyJson(writer, http.StatusServiceUnavailable, map[string]any{"code": "delete_failed", "error": err.Error()})
		return
	}
	if s.policy != nil && s.policy.ApplierFor(device.device.ID) != nil {
		job, err := s.policy.GenerateAndApply(request.Context(), device.device.ID, "routing-rule-delete")
		if err != nil {
			status, code := policyPlanApplyError(err)
			// The rule is already gone from desired state; tell the UI so it
			// does not offer a second delete, only a sync recovery.
			writePolicyJson(writer, status, map[string]any{"code": code, "error": err.Error(), "deleted": true, "desiredSaved": true})
			return
		}
		writePolicyJson(writer, http.StatusAccepted, map[string]any{"deleted": true, "job": job, "jobId": job.ID})
		return
	}
	writePolicyJson(writer, http.StatusOK, map[string]any{"deleted": true})
}

func writeRoutingRuleSaveError(writer http.ResponseWriter, err error) {
	status, code := http.StatusUnprocessableEntity, "invalid_routing_rule"
	var subjectErr *routingRuleSubjectError
	switch {
	case errors.As(err, &subjectErr):
		code = subjectErr.code
	case errors.Is(err, policyv2.ErrRoutingRuleNotFound):
		status, code = http.StatusNotFound, "routing_rule_not_found"
	case errors.Is(err, policyv2.ErrRevisionStale):
		status, code = http.StatusConflict, "revision_stale"
	case errors.Is(err, policyv2.ErrEgressNotFound):
		status, code = http.StatusUnprocessableEntity, "egress_not_found"
	case errors.Is(err, policyv2.ErrTargetListNotFound):
		status, code = http.StatusUnprocessableEntity, "target_list_not_found"
	case errors.Is(err, policyv2.ErrRoutingExcludedRequiresIngress):
		status, code = http.StatusUnprocessableEntity, "routing_excluded_requires_ingress"
	case errors.Is(err, policyv2.ErrRoutingSourceScopeConflict):
		status, code = http.StatusConflict, "routing_source_scope_conflict"
	case errors.Is(err, policyv2.ErrRoutingSourceScopeInvalid):
		status, code = http.StatusUnprocessableEntity, "invalid_routing_source_scope"
	case strings.Contains(err.Error(), "database"):
		status, code = http.StatusServiceUnavailable, "save_failed"
	}
	writePolicyJson(writer, status, map[string]any{"code": code, "error": err.Error()})
}

// Direct saved-rule writes share the RouterOS gate with proposal commits and
// FastTrack release. Otherwise a last-delete retry could race a new consumer.
func (s *Server) acquireRoutingRuleWrite(writer http.ResponseWriter, deviceID string) (func(), bool) {
	if s.policy == nil {
		return func() {}, true
	}
	release, ok := s.policy.WriteGate().TryAcquire(deviceID)
	if !ok {
		writePolicyJson(writer, http.StatusConflict, map[string]any{"code": "job_conflict", "error": "该设备有正在执行的策略应用任务，请等待完成"})
	}
	return release, ok
}
