package service

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	"rosboard/internal/model"
	"rosboard/internal/routeros"
)

type routeAttribution struct {
	Table            string
	Rule             string
	RuleID           string
	Destination      string
	RouteID          string
	RouteIDs         []string
	Gateways         []string
	RouteInterfaces  []string
	EgressInterfaces []string
	Basis            string
	State            string
}

// routeMatcher answers "which route does this connection take" from tables
// compiled once per route refresh, because it runs for every connection on
// every rate poll. The zero value has no rules and no routes.
type routeMatcher struct {
	rules  []compiledRule
	tables map[string]*compiledTable
}

type compiledRule struct {
	source, destination prefixMatch
	interfaceName       string
	table               string
	id, name            string
	discards, lookup    bool
	// Routes this short or shorter are ignored; -1 when unset.
	minPrefix int
}

// prefixMatch is a rule address condition: any address, one prefix, or (when
// the configured prefix cannot be parsed) nothing.
type prefixMatch struct {
	any    bool
	prefix netip.Prefix
}

type compiledTable struct {
	// Prefix lengths present per family, longest first.
	lengths4, lengths6 []int
	winners            map[netip.Prefix]routeAttribution
}

type interfaceTopology struct {
	physical  map[string]bool
	parents   map[string]string
	relations map[string][]model.InterfaceRelation
}

func newRouteMatcher(rules []routeros.RoutingRule, routes []routeros.RoutingRoute) routeMatcher {
	matcher := routeMatcher{tables: compileTables(routes)}
	for index, rule := range rules {
		// Rules are only consulted for unmarked connections, so a rule that
		// requires a routing mark can never match.
		if parseBool(rule.Disabled) || strings.TrimSpace(rule.RoutingMark) != "" {
			continue
		}
		action := strings.ToLower(strings.TrimSpace(rule.Action))
		compiled := compiledRule{
			source:        compilePrefixMatch(rule.SrcAddress),
			destination:   compilePrefixMatch(rule.DstAddress),
			interfaceName: strings.TrimSpace(rule.Interface),
			table:         normalizedTable(rule.Table),
			id:            stableRuleID(rule, index),
			name:          preferredName(rule.Comment, fmt.Sprintf("rule #%d", index+1)),
			discards:      action == "drop" || action == "unreachable",
			lookup:        strings.EqualFold(rule.Action, "lookup"),
			minPrefix:     -1,
		}
		if minimum, err := strconv.Atoi(strings.TrimSpace(rule.MinPrefix)); err == nil {
			compiled.minPrefix = minimum
		}
		matcher.rules = append(matcher.rules, compiled)
	}
	return matcher
}

// withTopology resolves the physical egress of every route. Call it while
// building the matcher, before sharing it.
func (m routeMatcher) withTopology(topology interfaceTopology) routeMatcher {
	for _, table := range m.tables {
		for prefix, winner := range table.winners {
			winner.EgressInterfaces = nil
			for _, name := range winner.RouteInterfaces {
				winner.EgressInterfaces = appendUniqueString(winner.EgressInterfaces, topology.physicalEgress(name))
			}
			table.winners[prefix] = winner
		}
	}
	return m
}

func compileTables(routes []routeros.RoutingRoute) map[string]*compiledTable {
	type candidate struct {
		route    routeros.RoutingRoute
		id       string
		distance int64
	}
	candidates := map[string]map[netip.Prefix][]candidate{}
	for index, route := range routes {
		if parseBool(route.Disabled) || !parseBool(route.Active) {
			continue
		}
		table := normalizedTable(route.RoutingTable)
		if candidates[table] == nil {
			candidates[table] = map[netip.Prefix][]candidate{}
		}
		for _, prefix := range routePrefixes(route.DstAddress) {
			candidates[table][prefix] = append(candidates[table][prefix], candidate{route: route, id: stableRouteID(route, index), distance: parseInt(route.Distance)})
		}
	}

	tables := make(map[string]*compiledTable, len(candidates))
	for name, byPrefix := range candidates {
		table := &compiledTable{winners: make(map[netip.Prefix]routeAttribution, len(byPrefix))}
		for prefix, group := range byPrefix {
			sort.SliceStable(group, func(i, j int) bool { return group[i].distance < group[j].distance })
			best := group[0]
			winner := routeAttribution{Destination: best.route.DstAddress, RouteID: best.id, State: "inferred"}
			for _, item := range group {
				if item.distance != best.distance || item.route.DstAddress != best.route.DstAddress {
					break
				}
				gateway, routeInterface := routeGatewayAndInterface(item.route)
				winner.RouteIDs = append(winner.RouteIDs, item.id)
				winner.Gateways = appendUniqueString(winner.Gateways, gateway)
				winner.RouteInterfaces = appendUniqueString(winner.RouteInterfaces, routeInterface)
			}
			if len(winner.RouteIDs) > 1 {
				winner.State = "ambiguous"
			}
			table.winners[prefix] = winner
			if prefix.Addr().Is4() {
				table.lengths4 = append(table.lengths4, prefix.Bits())
			} else {
				table.lengths6 = append(table.lengths6, prefix.Bits())
			}
		}
		table.lengths4 = descendingUnique(table.lengths4)
		table.lengths6 = descendingUnique(table.lengths6)
		tables[name] = table
	}
	return tables
}

func descendingUnique(values []int) []int {
	slices.Sort(values)
	values = slices.Compact(values)
	slices.Reverse(values)
	return values
}

// routePrefixes parses a route destination. RouterOS omits the destination of
// a default route, which then covers whichever family is being looked up.
func routePrefixes(destination string) []netip.Prefix {
	destination = strings.TrimSpace(destination)
	if destination == "" {
		return []netip.Prefix{netip.PrefixFrom(netip.IPv4Unspecified(), 0), netip.PrefixFrom(netip.IPv6Unspecified(), 0)}
	}
	if !strings.Contains(destination, "/") {
		address, ok := parseAddress(destination)
		if !ok {
			return nil
		}
		return []netip.Prefix{netip.PrefixFrom(address, address.BitLen())}
	}
	prefix, err := netip.ParsePrefix(destination)
	if err != nil {
		return nil
	}
	return []netip.Prefix{prefix.Masked()}
}

func compilePrefixMatch(value string) prefixMatch {
	value = strings.TrimSpace(value)
	if value == "" || value == "0.0.0.0/0" || value == "::/0" {
		return prefixMatch{any: true}
	}
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		return prefixMatch{}
	}
	return prefixMatch{prefix: prefix.Masked()}
}

func (p prefixMatch) contains(address netip.Addr) bool {
	return p.any || p.prefix.Contains(address)
}

// parseAddress accepts what net.ParseIP accepts, as a comparable value.
func parseAddress(value string) (netip.Addr, bool) {
	address, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil || address.Zone() != "" {
		return netip.Addr{}, false
	}
	return address.Unmap(), true
}

// lookup finds the longest matching prefix that is longer than minPrefix.
func (t *compiledTable) lookup(address netip.Addr, minPrefix int) (routeAttribution, bool) {
	if t == nil {
		return routeAttribution{}, false
	}
	lengths := t.lengths6
	if address.Is4() {
		lengths = t.lengths4
	}
	for _, bits := range lengths {
		if bits <= minPrefix {
			break
		}
		if winner, ok := t.winners[netip.PrefixFrom(address, bits).Masked()]; ok {
			return winner, true
		}
	}
	return routeAttribution{}, false
}

func newInterfaceTopology(interfaces []routeros.Interface, ethernet []routeros.EthernetInterface, pppoe []routeros.PPPoEClient, vlans []routeros.VLANInterface, bridgePorts []routeros.BridgePort) interfaceTopology {
	topology := interfaceTopology{physical: map[string]bool{}, parents: map[string]string{}, relations: map[string][]model.InterfaceRelation{}}
	for _, item := range ethernet {
		topology.physical[item.Name] = true
	}
	for _, item := range interfaces {
		if strings.EqualFold(strings.TrimSpace(item.Type), "ether") {
			topology.physical[item.Name] = true
		}
	}
	addParent := func(child, parent, kind string) {
		child, parent = strings.TrimSpace(child), strings.TrimSpace(parent)
		if child == "" || parent == "" {
			return
		}
		topology.parents[child] = parent
		topology.relations[child] = appendUniqueRelation(topology.relations[child], model.InterfaceRelation{Kind: kind, Interface: parent})
	}
	for _, item := range pppoe {
		addParent(item.Name, item.Interface, "carrier")
	}
	for _, item := range vlans {
		addParent(item.Name, item.Interface, "parent")
	}
	for _, item := range bridgePorts {
		member, bridge := strings.TrimSpace(item.Interface), strings.TrimSpace(item.Bridge)
		if member == "" || bridge == "" {
			continue
		}
		topology.relations[member] = appendUniqueRelation(topology.relations[member], model.InterfaceRelation{Kind: "bridge", Interface: bridge})
		topology.relations[bridge] = appendUniqueRelation(topology.relations[bridge], model.InterfaceRelation{Kind: "member", Interface: member})
	}
	for name := range topology.relations {
		sort.Slice(topology.relations[name], func(i, j int) bool {
			left, right := topology.relations[name][i], topology.relations[name][j]
			if left.Kind != right.Kind {
				return left.Kind < right.Kind
			}
			return left.Interface < right.Interface
		})
	}
	return topology
}

func appendUniqueRelation(relations []model.InterfaceRelation, relation model.InterfaceRelation) []model.InterfaceRelation {
	for _, existing := range relations {
		if existing == relation {
			return relations
		}
	}
	return append(relations, relation)
}

func (t interfaceTopology) physicalEgress(name string) string {
	visited := map[string]bool{}
	for name = strings.TrimSpace(name); name != "" && !visited[name]; name = strings.TrimSpace(t.parents[name]) {
		if t.physical[name] {
			return name
		}
		visited[name] = true
		if _, exists := t.parents[name]; !exists {
			return ""
		}
	}
	return ""
}

func (m routeMatcher) match(source, destination, inputInterface, routingMark string) routeAttribution {
	destinationAddress, ok := parseAddress(destination)
	if !ok {
		return routeAttribution{State: "unavailable", Basis: "invalid destination"}
	}

	result := routeAttribution{Table: strings.TrimSpace(routingMark), Basis: "routing mark", State: "inferred"}
	rule := compiledRule{minPrefix: -1}
	if result.Table == "" {
		result.Table, result.Basis = "main", "main table"
		// An unparsable source leaves the zero address, which no prefix contains.
		sourceAddress, _ := parseAddress(source)
		for _, candidate := range m.rules {
			if !candidate.source.contains(sourceAddress) || !candidate.destination.contains(destinationAddress) {
				continue
			}
			if candidate.interfaceName != "" {
				if inputInterface == "" {
					return routeAttribution{State: "unavailable", Basis: "incoming interface unavailable"}
				}
				if candidate.interfaceName != inputInterface {
					continue
				}
			}
			rule = candidate
			result.Table, result.Basis = rule.table, "routing rule"
			result.Rule, result.RuleID = rule.name, rule.id
			break
		}
		if rule.discards {
			return result
		}
	}

	winner, found := m.tables[result.Table].lookup(destinationAddress, rule.minPrefix)
	if !found && rule.lookup && result.Table != "main" {
		result.Table, result.Basis = "main", "routing rule fallback"
		winner, found = m.tables["main"].lookup(destinationAddress, -1)
	}
	if !found {
		result.State = "unavailable"
		return result
	}
	winner.Table, winner.Basis, winner.Rule, winner.RuleID = result.Table, result.Basis, result.Rule, result.RuleID
	return winner
}

func routeGatewayAndInterface(route routeros.RoutingRoute) (string, string) {
	value := strings.TrimSpace(preferredName(route.ImmediateGateway, route.Gateway))
	if value == "" {
		return "", ""
	}
	if separator := strings.LastIndex(value, "%"); separator > 0 && separator < len(value)-1 {
		return strings.TrimSpace(value[:separator]), strings.TrimSpace(value[separator+1:])
	}
	if net.ParseIP(value) == nil {
		return value, value
	}
	return value, ""
}

func appendUniqueString(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func normalizedTable(table string) string {
	table = strings.TrimSpace(table)
	if table == "" {
		return "main"
	}
	return table
}

func stableRuleID(rule routeros.RoutingRule, index int) string {
	return preferredName(rule.ID, fmt.Sprintf("rule:%d", index))
}

func stableRouteID(route routeros.RoutingRoute, index int) string {
	return preferredName(route.ID, fmt.Sprintf("route:%d", index))
}
