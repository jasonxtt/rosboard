package service

import (
	"context"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/config"
	"rosboard/internal/model"
	"rosboard/internal/routeros"
)

const (
	onDemandDiscoveryTTL     = 15 * time.Second
	onDemandDiscoveryTimeout = 8 * time.Second
)

type onDemandSnapshot struct {
	terminals []accesscontrol.Terminal
	scope     accesscontrol.Scope
	fetchedAt time.Time
}

// ScopeFromTerminalScope converts a projected model.TerminalScope into the
// accesscontrol.Scope representation consumed by access-control and policy
// planners.
func ScopeFromTerminalScope(projected model.TerminalScope) accesscontrol.Scope {
	prefixes := make([]accesscontrol.ScopePrefix, 0, len(projected.Prefixes))
	localInterfaces := make([]string, 0, len(projected.Interfaces)+len(projected.Prefixes))
	for _, prefix := range projected.Prefixes {
		if strings.TrimSpace(prefix.CIDR) == "" {
			continue
		}
		family := strings.ToLower(strings.TrimSpace(prefix.Family))
		if family == "" {
			parsed, parseErr := netip.ParsePrefix(strings.TrimSpace(prefix.CIDR))
			if parseErr != nil {
				continue
			}
			family = accesscontrol.FamilyIPv4
			if parsed.Addr().Is6() {
				family = accesscontrol.FamilyIPv6
			}
		}
		if family != accesscontrol.FamilyIPv4 && family != accesscontrol.FamilyIPv6 {
			continue
		}
		prefixes = append(prefixes, accesscontrol.ScopePrefix{CIDR: prefix.CIDR, Family: family, Interface: prefix.Interface})
		if strings.TrimSpace(prefix.Interface) != "" {
			localInterfaces = append(localInterfaces, prefix.Interface)
		}
	}
	for _, iface := range projected.Interfaces {
		if strings.EqualFold(strings.TrimSpace(iface.Role), "lan") && strings.TrimSpace(iface.Name) != "" {
			localInterfaces = append(localInterfaces, iface.Name)
		}
	}
	return accesscontrol.Scope{Prefixes: prefixes, LocalInterfaces: localInterfaces}
}

// DiscoverTerminalsAndScope performs a lightweight, on-demand RouterOS read of
// topology, DHCP leases, ARP entries, and IPv6 neighbors for management-only
// devices that do not run a background Monitor.
func DiscoverTerminalsAndScope(ctx context.Context, cfg config.RouterOSConfig, client *routeros.Client) ([]accesscontrol.Terminal, accesscontrol.Scope) {
	if client == nil {
		return []accesscontrol.Terminal{}, accesscontrol.Scope{}
	}
	queryCtx, cancel := context.WithTimeout(ctx, onDemandDiscoveryTimeout)
	defer cancel()

	interfaces, err := client.Interfaces(queryCtx)
	if err != nil {
		return []accesscontrol.Terminal{}, accesscontrol.Scope{}
	}
	ipv4Addresses, _ := client.IPAddresses(queryCtx)
	ipv6Addresses, _ := client.IPv6Addresses(queryCtx)
	interfaceLists, _ := client.InterfaceLists(queryCtx)
	listMembers, _ := client.InterfaceListMembers(queryCtx)
	dhcpServers, _ := client.DHCPServers(queryCtx)
	dhcpClients, _ := client.DHCPClients(queryCtx)
	nds, _ := client.IPv6NDs(queryCtx)
	ndPrefixes, _ := client.IPv6NDPrefixes(queryCtx)
	routes, err := client.RoutingRoutes(queryCtx)
	if err != nil {
		if ipRoutes, fallbackErr := client.IPRoutes(queryCtx); fallbackErr == nil {
			routes = make([]routeros.RoutingRoute, 0, len(ipRoutes))
			for _, route := range ipRoutes {
				routes = append(routes, routeros.RoutingRoute{
					ID: route.ID, AFI: "ip4", DstAddress: route.DstAddress, Gateway: route.Gateway,
					RoutingTable: route.RoutingTable, Distance: route.Distance, Active: route.Active,
					Disabled: route.Disabled, PrefSrc: route.PrefSrc, Static: route.Static,
					Connect: route.Connect, Comment: route.Comment,
				})
			}
		}
	}

	routerAddresses := deriveRouterAddresses(ipv4Addresses, ipv6Addresses)
	scope := deriveTerminalScope(cfg, interfaces, ipv4Addresses, ipv6Addresses, interfaceLists, listMembers, dhcpServers, dhcpClients, nds, ndPrefixes, routes)
	localCIDRs := scopeNetworks(scope)
	accessScope := ScopeFromTerminalScope(scope.projection())

	leases, _ := client.DHCPLeases(queryCtx)
	arpEntries, _ := client.ARPEntries(queryCtx)
	ipv6Neighbors, _ := client.IPv6Neighbors(queryCtx)

	terminals := buildOnDemandTerminals(localCIDRs, routerAddresses, leases, arpEntries, ipv6Neighbors)
	return terminals, accessScope
}

func buildOnDemandTerminals(
	localCIDRs []*net.IPNet,
	routerAddresses map[string]routerAssignedAddress,
	leases []routeros.DHCPLease,
	arpEntries []routeros.ARPEntry,
	ipv6Neighbors []routeros.IPv6Neighbor,
) []accesscontrol.Terminal {
	macByAddress := map[string]string{}
	nameByAddress := map[string]string{}
	nameByMAC := map[string]string{}

	for _, lease := range leases {
		address := strings.TrimSpace(lease.Address)
		mac := normalizeMAC(lease.MACAddress)
		name := preferredName(lease.Comment, lease.HostName)
		if address != "" && mac != "" {
			macByAddress[address] = mac
		}
		if address != "" && name != "" {
			nameByAddress[address] = name
		}
		if mac != "" && name != "" {
			nameByMAC[mac] = name
		}
	}
	for _, entry := range arpEntries {
		address := strings.TrimSpace(entry.Address)
		mac := normalizeMAC(entry.MACAddress)
		if address != "" && mac != "" {
			macByAddress[address] = mac
		}
	}
	for _, neighbor := range ipv6Neighbors {
		address := strings.TrimSpace(neighbor.Address)
		mac := normalizeMAC(neighbor.MACAddress)
		if address != "" && mac != "" {
			macByAddress[address] = mac
		}
	}

	type acc struct {
		id          string
		displayName string
		macAddress  string
		ipv4        map[string]struct{}
		ipv6        map[string]struct{}
	}
	builders := map[string]*acc{}
	record := func(address, family, mac string) {
		mac = normalizeMAC(mac)
		id := terminalIdentity(mac, address, routerAddresses)
		if id == routerTerminalID {
			return
		}
		item, exists := builders[id]
		if !exists {
			item = &acc{
				id:          id,
				displayName: preferredName(nameByAddress[address], nameByMAC[mac]),
				macAddress:  mac,
				ipv4:        map[string]struct{}{},
				ipv6:        map[string]struct{}{},
			}
			builders[id] = item
		}
		if item.displayName == "" {
			item.displayName = preferredName(nameByAddress[address], nameByMAC[mac])
		}
		if mac != "" {
			item.macAddress = mac
		}
		switch family {
		case "ipv4":
			item.ipv4[address] = struct{}{}
		case "ipv6":
			item.ipv6[address] = struct{}{}
		}
	}

	for _, lease := range leases {
		if !strings.EqualFold(lease.Status, "bound") {
			continue
		}
		address := strings.TrimSpace(lease.Address)
		if address == "" || !terminalDiscoveryInScope(localCIDRs, address) {
			continue
		}
		record(address, "ipv4", macByAddress[address])
	}
	for _, entry := range arpEntries {
		address := strings.TrimSpace(entry.Address)
		if address == "" || normalizeMAC(entry.MACAddress) == "" || !terminalDiscoveryInScope(localCIDRs, address) {
			continue
		}
		record(address, "ipv4", macByAddress[address])
	}
	for _, neighbor := range ipv6Neighbors {
		address := strings.TrimSpace(neighbor.Address)
		if address == "" || normalizeMAC(neighbor.MACAddress) == "" || !terminalDiscoveryInScope(localCIDRs, address) {
			continue
		}
		record(address, "ipv6", macByAddress[address])
	}

	result := make([]accesscontrol.Terminal, 0, len(builders))
	for _, item := range builders {
		ipv4 := sortedSetKeys(item.ipv4)
		ipv6 := sortedSetKeys(item.ipv6)
		displayName := item.displayName
		if displayName == "" {
			if len(ipv4) > 0 {
				displayName = ipv4[0]
			} else if len(ipv6) > 0 {
				displayName = ipv6[0]
			} else if item.macAddress != "" {
				displayName = item.macAddress
			} else {
				displayName = item.id
			}
		}
		result = append(result, accesscontrol.Terminal{
			ID:          item.id,
			DisplayName: displayName,
			MACAddress:  item.macAddress,
			IPv4:        ipv4,
			IPv6:        ipv6,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].DisplayName != result[j].DisplayName {
			return result[i].DisplayName < result[j].DisplayName
		}
		return result[i].ID < result[j].ID
	})
	return result
}

func sortedSetKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
