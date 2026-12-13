package policyv2

import (
	"net/netip"
	"slices"
	"testing"
)

func TestSubtractPrefixesIPv4AndIPv6(t *testing.T) {
	got := SubtractPrefixes([]string{"10.0.0.0/24"}, []string{"10.0.0.10"}, FamilyIPv4)
	if len(got) == 0 {
		t.Fatalf("expected non-empty remaining IPv4 prefixes")
	}
	excluded := netip.MustParseAddr("10.0.0.10")
	included := netip.MustParseAddr("10.0.0.11")
	outside := netip.MustParseAddr("10.0.1.1")
	foundIncluded := false
	for _, raw := range got {
		prefix := netip.MustParsePrefix(raw)
		if prefix.Contains(excluded) {
			t.Fatalf("excluded address %s still matched by %s", excluded, raw)
		}
		if prefix.Contains(outside) {
			t.Fatalf("outside address %s unexpectedly matched by %s", outside, raw)
		}
		if prefix.Contains(included) {
			foundIncluded = true
		}
	}
	if !foundIncluded {
		t.Fatalf("expected %s to remain covered by %v", included, got)
	}

	// Exact full subtraction removes everything.
	if empty := SubtractPrefixes([]string{"10.0.0.0/24"}, []string{"10.0.0.0/23"}, FamilyIPv4); len(empty) != 0 {
		t.Fatalf("expected full subtraction to return empty, got %v", empty)
	}

	// IPv6 subtraction keeps sibling space and excludes exact address.
	gotV6 := SubtractPrefixes([]string{"fd00::/64"}, []string{"fd00::1"}, FamilyIPv6)
	if len(gotV6) != 64 {
		t.Fatalf("expected 64 split prefixes when subtracting /128 from /64, got %d", len(gotV6))
	}
	exclV6 := netip.MustParseAddr("fd00::1")
	inclV6 := netip.MustParseAddr("fd00::2")
	foundV6 := false
	for _, raw := range gotV6 {
		prefix := netip.MustParsePrefix(raw)
		if prefix.Contains(exclV6) {
			t.Fatalf("excluded IPv6 %s still matched by %s", exclV6, raw)
		}
		if prefix.Contains(inclV6) {
			foundV6 = true
		}
	}
	if !foundV6 {
		t.Fatalf("expected %s to remain covered in IPv6 split", inclV6)
	}
}

func TestLocalExclusionPrefixesIncludesDiscoveredLAN(t *testing.T) {
	gotV4 := LocalExclusionPrefixes(FamilyIPv4, []string{"100.64.10.0/24", "fd00::/64"})
	if !slices.Contains(gotV4, "192.168.0.0/16") || !slices.Contains(gotV4, "100.64.10.0/24") {
		t.Fatalf("unexpected IPv4 local exclusions: %v", gotV4)
	}
	if slices.Contains(gotV4, "fd00::/64") {
		t.Fatalf("IPv4 local exclusions must not contain IPv6 prefix: %v", gotV4)
	}

	gotV6 := LocalExclusionPrefixes(FamilyIPv6, []string{"240e:1234:5678::/64", "10.0.0.0/24"})
	if !slices.Contains(gotV6, "fe80::/10") || !slices.Contains(gotV6, "240e:1234:5678::/64") {
		t.Fatalf("unexpected IPv6 local exclusions: %v", gotV6)
	}
}
