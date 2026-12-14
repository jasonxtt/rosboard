package policyv2

import (
	"net/netip"
	"sort"
	"strings"
)

// Standard non-public IPv4/IPv6 ranges excluded when compiling an "internet"
// target for mangle-level routing/direct rules (in addition to all live
// RouterOS LAN prefixes discovered by the monitor/on-demand scope).
var (
	standardLocalIPv4Prefixes = []string{
		"0.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"169.254.0.0/16",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"224.0.0.0/4",
		"240.0.0.0/4",
	}
	standardLocalIPv6Prefixes = []string{
		"::1/128",
		"fc00::/7",
		"fe80::/10",
		"ff00::/8",
	}
)

// LocalExclusionPrefixes returns the canonical sorted list of non-internet
// destination prefixes for one address family: standard private/link-local/
// multicast ranges plus any RouterOS locally discovered LAN prefixes.
func LocalExclusionPrefixes(family AddressFamily, discoveredLAN []string) []string {
	var defaults []string
	switch family {
	case FamilyIPv4:
		defaults = standardLocalIPv4Prefixes
	case FamilyIPv6:
		defaults = standardLocalIPv6Prefixes
	default:
		return nil
	}
	wantIPv4 := family == FamilyIPv4
	seen := make(map[string]bool, len(defaults)+len(discoveredLAN))
	result := make([]string, 0, len(defaults)+len(discoveredLAN))
	add := func(raw string) {
		prefix, ok := parseCanonicalPrefix(raw, wantIPv4)
		if !ok {
			return
		}
		text := prefix.String()
		if !seen[text] {
			seen[text] = true
			result = append(result, text)
		}
	}
	for _, value := range defaults {
		add(value)
	}
	for _, value := range discoveredLAN {
		add(value)
	}
	sort.Strings(result)
	return result
}

// SubtractPrefixes returns the exact set difference (base \ exclude) for one
// address family as canonical sorted CIDR strings. Invalid or cross-family
// entries are ignored.
func SubtractPrefixes(base, exclude []string, family AddressFamily) []string {
	if family != FamilyIPv4 && family != FamilyIPv6 {
		return nil
	}
	wantIPv4 := family == FamilyIPv4
	current := make([]netip.Prefix, 0, len(base))
	for _, raw := range base {
		if prefix, ok := parseCanonicalPrefix(raw, wantIPv4); ok {
			current = append(current, prefix)
		}
	}
	if len(current) == 0 {
		return nil
	}
	exclusions := make([]netip.Prefix, 0, len(exclude))
	for _, raw := range exclude {
		if prefix, ok := parseCanonicalPrefix(raw, wantIPv4); ok {
			exclusions = append(exclusions, prefix)
		}
	}
	for _, cut := range exclusions {
		if len(current) == 0 {
			break
		}
		next := make([]netip.Prefix, 0, len(current))
		for _, candidate := range current {
			next = append(next, subtractSinglePrefix(candidate, cut)...)
		}
		current = next
	}
	seen := make(map[string]bool, len(current))
	result := make([]string, 0, len(current))
	for _, prefix := range current {
		text := prefix.Masked().String()
		if !seen[text] {
			seen[text] = true
			result = append(result, text)
		}
	}
	sort.Strings(result)
	return result
}

func parseCanonicalPrefix(raw string, wantIPv4 bool) (netip.Prefix, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Prefix{}, false
	}
	if prefix, err := netip.ParsePrefix(raw); err == nil {
		if prefix.Addr().Zone() != "" || prefix.Addr().Is4() != wantIPv4 {
			return netip.Prefix{}, false
		}
		return prefix.Masked(), true
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" || addr.Is4() != wantIPv4 {
		return netip.Prefix{}, false
	}
	bits := 128
	if wantIPv4 {
		bits = 32
	}
	return netip.PrefixFrom(addr, bits), true
}

func subtractSinglePrefix(base, cut netip.Prefix) []netip.Prefix {
	base = base.Masked()
	cut = cut.Masked()
	if !base.Overlaps(cut) {
		return []netip.Prefix{base}
	}
	if cut.Bits() <= base.Bits() {
		return nil
	}
	remaining := make([]netip.Prefix, 0, cut.Bits()-base.Bits())
	current := base
	for current.Bits() < cut.Bits() {
		half0, half1 := splitPrefix(current)
		if half0.Overlaps(cut) {
			remaining = append(remaining, half1)
			current = half0
		} else {
			remaining = append(remaining, half0)
			current = half1
		}
	}
	return remaining
}

func splitPrefix(prefix netip.Prefix) (netip.Prefix, netip.Prefix) {
	prefix = prefix.Masked()
	bit := prefix.Bits()
	raw := prefix.Addr().AsSlice()
	left := append([]byte(nil), raw...)
	right := append([]byte(nil), raw...)
	right[bit/8] |= 1 << (7 - (bit % 8))
	leftAddr, _ := netip.AddrFromSlice(left)
	rightAddr, _ := netip.AddrFromSlice(right)
	return netip.PrefixFrom(leftAddr, bit+1), netip.PrefixFrom(rightAddr, bit+1)
}
