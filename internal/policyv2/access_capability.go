package policyv2

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"rosboard/internal/routeros"
)

func accessCapabilityBlockers(ctx context.Context, mutation PolicyMutation, desired []DesiredObject) ([]PlanIssue, error) {
	ordered, scheduled := accessFilterMenus(desired)
	if len(ordered) == 0 && len(scheduled) == 0 {
		return nil, nil
	}
	if len(ordered) > 0 {
		verifier, ok := mutation.(AccessCapabilityVerifier)
		if !ok {
			return accessCapabilityIssues(ordered, errors.New("RouterOS 写入客户端不支持访问控制能力探测")), nil
		}
		if err := verifier.VerifyAccessControlCapabilities(ctx, ordered); err != nil {
			return accessCapabilityIssues(ordered, err), nil
		}
	}
	if len(scheduled) == 0 {
		return nil, nil
	}
	timeVerifier, ok := mutation.(AccessTimeCapabilityVerifier)
	if !ok {
		return accessTimeCapabilityIssues(scheduled, errors.New("RouterOS 写入客户端不支持时间计划能力探测")), nil
	}
	if err := timeVerifier.VerifyAccessControlTimeCapabilities(ctx, scheduled); err != nil {
		return accessTimeCapabilityIssues(scheduled, err), nil
	}
	return nil, nil
}

func accessFilterMenus(desired []DesiredObject) (ordered, scheduled []routeros.MutationMenu) {
	menus := make(map[routeros.MutationMenu]bool)
	scheduledMenus := make(map[routeros.MutationMenu]bool)
	for _, object := range desired {
		if object.Fields["chain"] == "" {
			continue
		}
		menu := routeros.MutationMenu(object.Menu)
		isAccessOrGuard := strings.HasPrefix(object.LogicalID, "access:") || strings.HasPrefix(object.LogicalID, "traffic-guard:")
		if isAccessOrGuard && (menu == routeros.MenuIPFirewallFilter || menu == routeros.MenuIPv6FirewallFilter) {
			menus[menu] = true
		}
		if strings.TrimSpace(object.Fields["time"]) != "" &&
			(menu == routeros.MenuIPFirewallFilter || menu == routeros.MenuIPv6FirewallFilter ||
				menu == routeros.MenuIPFirewallMangle || menu == routeros.MenuIPv6FirewallMangle) {
			scheduledMenus[menu] = true
		}
	}
	ordered = make([]routeros.MutationMenu, 0, len(menus))
	for menu := range menus {
		ordered = append(ordered, menu)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	for menu := range scheduledMenus {
		scheduled = append(scheduled, menu)
	}
	sort.Slice(scheduled, func(i, j int) bool { return scheduled[i] < scheduled[j] })
	return ordered, scheduled
}

// scheduledAccessRuntimeBlockers checks runtime conditions that can change
// outside rosboard. Unlike the mutation capability probes, this check must run
// even when the desired graph already matches RouterOS and the plan has no
// operations.
func scheduledAccessRuntimeBlockers(ctx context.Context, mutation PolicyMutation, desired []DesiredObject) ([]PlanIssue, error) {
	for _, object := range desired {
		if !strings.HasPrefix(object.LogicalID, "access:") || object.Menu != string(routeros.MenuIPFirewallFilter) || object.Fields["chain"] == "" {
			continue
		}
		if strings.TrimSpace(object.Fields["time"]) == "" || desiredObjectDisabled(object) {
			continue
		}
		return scheduledAccessFastTrackBlockers(ctx, mutation)
	}
	return nil, nil
}

func desiredObjectDisabled(object DesiredObject) bool {
	switch strings.ToLower(strings.TrimSpace(object.Fields["disabled"])) {
	case "yes", "true":
		return true
	default:
		return false
	}
}

func accessCapabilityIssues(menus []routeros.MutationMenu, err error) []PlanIssue {
	issues := make([]PlanIssue, 0, len(menus))
	for _, menu := range menus {
		family := string(FamilyIPv4)
		if menu == routeros.MenuIPv6FirewallFilter {
			family = string(FamilyIPv6)
		}
		issues = append(issues, PlanIssue{
			Code: "routeros_access_filter_capability_unverified", Status: "blocker", Family: family,
			Reason: fmt.Sprintf("无法证明 RouterOS %s 过滤器支持访问控制所需的 address-list、jump/return、drop 及 reject-with=tcp-reset 能力：%v", family, err),
		})
	}
	return issues
}

func accessTimeCapabilityIssues(menus []routeros.MutationMenu, err error) []PlanIssue {
	issues := make([]PlanIssue, 0, len(menus))
	for _, menu := range menus {
		family := string(FamilyIPv4)
		if menu == routeros.MenuIPv6FirewallFilter || menu == routeros.MenuIPv6FirewallMangle {
			family = string(FamilyIPv6)
		}
		issues = append(issues, PlanIssue{
			Code: "routeros_access_time_capability_unverified", Status: "blocker", Family: family,
			Reason: fmt.Sprintf("无法证明 RouterOS %s (%s) 支持时间计划的 time 匹配器；定时规则已阻止同步：%v", family, menu, err),
		})
	}
	return issues
}

const scheduledAccessFastTrackCode = "routeros_access_scheduled_fasttrack_unverified"

func scheduledAccessFastTrackBlockers(ctx context.Context, mutation PolicyMutation) ([]PlanIssue, error) {
	objects, err := mutation.List(ctx, routeros.MenuIPFirewallFilter, routeros.MutationQuery{
		Proplist: []string{".id", "action", "disabled"},
	})
	if err != nil {
		return []PlanIssue{scheduledAccessFastTrackIssue(fmt.Errorf("无法读取 IPv4 firewall filter：%w", err))}, nil
	}
	for _, object := range objects {
		if !strings.EqualFold(strings.TrimSpace(object["action"]), "fasttrack-connection") {
			continue
		}
		disabled, err := object.Bool("disabled")
		if err != nil {
			return []PlanIssue{scheduledAccessFastTrackIssue(fmt.Errorf("FastTrack 规则 %q 的 disabled 状态无效：%w", object.ID(), err))}, nil
		}
		if !disabled {
			return []PlanIssue{scheduledAccessFastTrackIssue(fmt.Errorf("发现启用中的 FastTrack 规则 %q", object.ID()))}, nil
		}
	}
	return nil, nil
}

func scheduledAccessFastTrackIssue(err error) PlanIssue {
	return PlanIssue{
		Code: scheduledAccessFastTrackCode, Status: "blocker", Family: string(FamilyIPv4),
		Reason: fmt.Sprintf("无法证明限时访问规则会在窗口开始后重新检查已有 IPv4 连接；请停用或排除 FastTrack 后再应用：%v", err),
	}
}
