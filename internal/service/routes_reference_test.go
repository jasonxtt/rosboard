package service

import (
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"rosboard/internal/routeros"
)

// referenceMatcher is the original scan over every route. It is far too slow
// for the collector but simple enough to define the expected attribution.
type referenceMatcher struct {
	rules    []routeros.RoutingRule
	routes   []routeros.RoutingRoute
	topology interfaceTopology
}

func (m referenceMatcher) match(family, source, destination, inputInterface, routingMark string) routeAttribution {
	destinationIP := net.ParseIP(strings.TrimSpace(destination))
	if destinationIP == nil {
		return routeAttribution{State: "unavailable", Basis: "invalid destination"}
	}
	table := strings.TrimSpace(routingMark)
	basis := "routing mark"
	var matchedRule routeros.RoutingRule
	matchedRuleIndex := -1
	if table == "" {
		basis = "routing rule"
		for index, rule := range m.rules {
			if parseBool(rule.Disabled) || !addressMatches(source, rule.SrcAddress) || !addressMatches(destination, rule.DstAddress) {
				continue
			}
			if mark := strings.TrimSpace(rule.RoutingMark); mark != "" && mark != routingMark {
				continue
			}
			if required := strings.TrimSpace(rule.Interface); required != "" {
				if inputInterface == "" {
					return routeAttribution{State: "unavailable", Basis: "incoming interface unavailable"}
				}
				if required != inputInterface {
					continue
				}
			}
			matchedRule = rule
			matchedRuleIndex = index
			table = strings.TrimSpace(rule.Table)
			if table == "" {
				table = "main"
			}
			break
		}
		if table == "" {
			table = "main"
			basis = "main table"
		}
	}

	attribution := routeAttribution{Table: table, Basis: basis, State: "inferred"}
	if matchedRuleIndex >= 0 {
		attribution.RuleID = stableRuleID(matchedRule, matchedRuleIndex)
		attribution.Rule = preferredName(matchedRule.Comment, fmt.Sprintf("rule #%d", matchedRuleIndex+1))
		switch strings.ToLower(strings.TrimSpace(matchedRule.Action)) {
		case "drop", "unreachable":
			return attribution
		}
	}

	candidates := make([]struct {
		index    int
		route    routeros.RoutingRoute
		prefix   int
		distance int64
	}, 0)
	for index, route := range m.routes {
		if parseBool(route.Disabled) || !parseBool(route.Active) || normalizedTable(route.RoutingTable) != normalizedTable(table) {
			continue
		}
		_, network, err := net.ParseCIDR(normalizeRoutePrefix(route.DstAddress, family))
		if err != nil || !network.Contains(destinationIP) {
			continue
		}
		ones, _ := network.Mask.Size()
		if matchedRuleIndex >= 0 && strings.TrimSpace(matchedRule.MinPrefix) != "" {
			minimum, parseErr := strconv.Atoi(strings.TrimSpace(matchedRule.MinPrefix))
			if parseErr == nil && ones <= minimum {
				continue
			}
		}
		candidates = append(candidates, struct {
			index    int
			route    routeros.RoutingRoute
			prefix   int
			distance int64
		}{index: index, route: route, prefix: ones, distance: parseInt(route.Distance)})
	}
	if len(candidates) == 0 && matchedRuleIndex >= 0 && strings.EqualFold(matchedRule.Action, "lookup") && normalizedTable(table) != "main" {
		fallback := referenceMatcher{routes: m.routes, topology: m.topology}.match(family, source, destination, inputInterface, "main")
		fallback.Rule = attribution.Rule
		fallback.RuleID = attribution.RuleID
		fallback.Basis = "routing rule fallback"
		return fallback
	}
	if len(candidates) == 0 {
		attribution.State = "unavailable"
		return attribution
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].prefix != candidates[j].prefix {
			return candidates[i].prefix > candidates[j].prefix
		}
		return candidates[i].distance < candidates[j].distance
	})
	best := candidates[0]
	attribution.Destination = best.route.DstAddress
	attribution.RouteID = stableRouteID(best.route, best.index)
	for _, candidate := range candidates {
		if candidate.prefix != best.prefix || candidate.distance != best.distance || candidate.route.DstAddress != best.route.DstAddress {
			break
		}
		gateway, routeInterface := routeGatewayAndInterface(candidate.route)
		attribution.RouteIDs = append(attribution.RouteIDs, stableRouteID(candidate.route, candidate.index))
		attribution.Gateways = appendUniqueString(attribution.Gateways, gateway)
		attribution.RouteInterfaces = appendUniqueString(attribution.RouteInterfaces, routeInterface)
		attribution.EgressInterfaces = appendUniqueString(attribution.EgressInterfaces, m.topology.physicalEgress(routeInterface))
	}
	if len(attribution.RouteIDs) > 1 {
		attribution.State = "ambiguous"
	}
	return attribution
}

func addressMatches(address, prefix string) bool {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" || prefix == "0.0.0.0/0" || prefix == "::/0" {
		return true
	}
	ip := net.ParseIP(strings.TrimSpace(address))
	_, network, err := net.ParseCIDR(prefix)
	return err == nil && ip != nil && network.Contains(ip)
}

func normalizeRoutePrefix(prefix, family string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix != "" {
		if strings.Contains(prefix, "/") {
			return prefix
		}
		if strings.Contains(prefix, ":") {
			return prefix + "/128"
		}
		return prefix + "/32"
	}
	if family == "ipv6" {
		return "::/0"
	}
	return "0.0.0.0/0"
}

func TestRouteMatcherAgreesWithFullScan(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	pick := func(values ...string) string { return values[random.IntN(len(values))] }
	prefix := func() string {
		if random.IntN(4) == 0 {
			address := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, byte(random.IntN(2)), 15: byte(random.IntN(4))})
			return fmt.Sprintf("%s/%d", address, random.IntN(129))
		}
		return fmt.Sprintf("10.%d.%d.%d/%d", random.IntN(2), random.IntN(2), random.IntN(4), random.IntN(33))
	}
	address := func(family string) string {
		if family == "ipv6" {
			return fmt.Sprintf("2001:db8:%d00::%d", random.IntN(2), random.IntN(4))
		}
		return fmt.Sprintf("10.%d.%d.%d", random.IntN(2), random.IntN(2), random.IntN(4))
	}
	topology := newInterfaceTopology(nil, []routeros.EthernetInterface{{Name: "ether1"}}, []routeros.PPPoEClient{{Name: "pppoe-out1", Interface: "ether1"}}, nil, nil)

	states := map[string]int{}
	for range 3000 {
		rules := make([]routeros.RoutingRule, random.IntN(5))
		for index := range rules {
			rules[index] = routeros.RoutingRule{
				ID: pick("", "*1"), Comment: pick("", "vpn"), Disabled: pick("", "", "true"),
				SrcAddress: pick("", "0.0.0.0/0", "::/0", "broken", prefix()), DstAddress: pick("", "", prefix()),
				Interface: pick("", "", "lan", "guest"), RoutingMark: pick("", "", "", "vpn"),
				Table: pick("", "main", "vpn", "missing"), Action: pick("lookup", "lookup", "lookup-only-in-table", "drop", "unreachable", " Drop ", ""),
				MinPrefix: pick("", "", "0", "8", "x"),
			}
		}
		routes := make([]routeros.RoutingRoute, random.IntN(30))
		for index := range routes {
			routes[index] = routeros.RoutingRoute{
				ID: pick("", fmt.Sprintf("*%d", index)), DstAddress: pick("", "0.0.0.0/0", "::/0", "10.0.0.1", "2001:db8::1", "broken", prefix(), prefix(), prefix()),
				RoutingTable: pick("", "main", "vpn"), Distance: pick("1", "1", "2", ""), Active: pick("true", "true", "true", "false"), Disabled: pick("", "", "", "true"),
				Gateway: pick("", "192.0.2.1", "pppoe-out1"), ImmediateGateway: pick("", "", "192.0.2.9%ether1", "wireguard1"),
			}
		}
		want := referenceMatcher{rules: rules, routes: routes, topology: topology}
		got := newRouteMatcher(rules, routes).withTopology(topology)
		for range 20 {
			family := pick("ipv4", "ipv4", "ipv6")
			source, destination := address(family), address(family)
			if random.IntN(20) == 0 {
				source = pick("", "broken")
			}
			if random.IntN(40) == 0 {
				destination = pick("", "broken", "fe80::1%ether1")
			}
			input, mark := pick("", "lan", "guest"), pick("", "", "", "vpn", " main ", "missing", " ")
			expected := want.match(family, source, destination, input, mark)
			actual := got.match(source, destination, input, mark)
			if !reflect.DeepEqual(actual, expected) {
				t.Fatalf("match(%q, %q, %q, %q)\n got %#v\nwant %#v\nrules %#v\nroutes %#v", source, destination, input, mark, actual, expected, rules, routes)
			}
			states[expected.Basis+"/"+expected.State]++
		}
	}
	for _, state := range []string{"routing mark/inferred", "routing rule/inferred", "routing rule/ambiguous", "routing rule fallback/inferred", "main table/inferred", "main table/unavailable"} {
		if states[state] < 20 {
			t.Fatalf("generator barely covers %s: %v", state, states)
		}
	}
}
