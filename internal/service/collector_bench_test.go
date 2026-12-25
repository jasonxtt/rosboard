package service

import (
	"context"
	"fmt"
	"io"
	"log"
	"strconv"
	"testing"
	"time"

	"rosboard/internal/model"
	"rosboard/internal/routeros"
	"rosboard/internal/store"
)

// collectorLoad is a synthetic RouterOS state shaped like a busy LAN: each
// terminal owns a share of the connection table and the main table carries a
// default route plus many specific prefixes, as split-routing setups do.
type collectorLoad struct {
	terminals, connections, routes int
}

func (l collectorLoad) String() string {
	return fmt.Sprintf("terminals=%d/conns=%d/routes=%d", l.terminals, l.connections, l.routes)
}

var collectorLoads = []collectorLoad{
	{terminals: 50, connections: 2000, routes: 20},
	{terminals: 200, connections: 10000, routes: 200},
	{terminals: 200, connections: 10000, routes: 5000},
}

func (l collectorLoad) terminalAddress(index int) string {
	return fmt.Sprintf("10.0.%d.%d", index/250, index%250+2)
}

func (l collectorLoad) arp() []routeros.ARPEntry {
	entries := make([]routeros.ARPEntry, l.terminals)
	for index := range entries {
		entries[index] = routeros.ARPEntry{
			Address: l.terminalAddress(index), MACAddress: fmt.Sprintf("00:11:22:33:%02X:%02X", index/256, index%256),
			Interface: "lan", Status: "reachable",
		}
	}
	return entries
}

// table returns the connection table at one poll. Between polls about a fifth
// of the connections move bytes; the rest are idle, as in a real table.
func (l collectorLoad) table(poll int) []routeros.FirewallConnection {
	connections := make([]routeros.FirewallConnection, l.connections)
	for index := range connections {
		remote := fmt.Sprintf("%d.%d.%d.%d", 11+index%180, index/7%250, index/11%250, index%250+1)
		transferred := 1000 + index
		rate := "0"
		if index%5 == 0 {
			transferred += poll * 5000
			rate = "40000"
		}
		connections[index] = routeros.FirewallConnection{
			ID: "*" + strconv.FormatInt(int64(index+1), 16), Protocol: "tcp",
			SrcAddress: l.terminalAddress(index % l.terminals), SrcPort: strconv.Itoa(20000 + index%40000),
			DstAddress: remote, DstPort: "443", ReplySrcAddress: remote, ReplySrcPort: "443",
			ReplyDstAddress: "203.0.113.10", ReplyDstPort: strconv.Itoa(20000 + index%40000),
			OrigBytes: strconv.Itoa(transferred), ReplBytes: strconv.Itoa(transferred * 9), OrigRate: rate, ReplRate: rate,
			SeenReply: "true", Assured: "true",
		}
	}
	return connections
}

func (l collectorLoad) matcher() routeMatcher {
	routes := make([]routeros.RoutingRoute, 0, l.routes)
	routes = append(routes, routeros.RoutingRoute{ID: "*0", DstAddress: "0.0.0.0/0", RoutingTable: "main", ImmediateGateway: "pppoe-out1", Distance: "1", Active: "true"})
	for index := 1; index < l.routes; index++ {
		routes = append(routes, routeros.RoutingRoute{
			ID: "*" + strconv.FormatInt(int64(index), 16), DstAddress: fmt.Sprintf("%d.%d.%d.0/24", 11+index%180, index/7%250, index/11%250),
			RoutingTable: "main", ImmediateGateway: "10.0.2.1%wan2", Distance: "1", Active: "true",
		})
	}
	rules := []routeros.RoutingRule{
		{ID: "*1", SrcAddress: "10.0.9.0/24", Action: "lookup", Table: "guest"},
		{ID: "*2", DstAddress: "10.0.0.0/8", Action: "lookup-only-in-table", Table: "main"},
	}
	topology := newInterfaceTopology([]routeros.Interface{{Name: "wan", Type: "ether"}, {Name: "wan2", Type: "ether"}}, nil, []routeros.PPPoEClient{{Name: "pppoe-out1", Interface: "wan"}}, nil, nil)
	return newRouteMatcher(rules, routes).withTopology(topology)
}

func openBenchStore(b testing.TB) *store.Store {
	b.Helper()
	storage, err := store.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = storage.Close() })
	return storage
}

var benchCIDRs = parseCIDRs([]string{"10.0.0.0/16"})

// BenchmarkBuildTerminals covers one terminal refresh after the RouterOS
// responses have arrived: correlation, attribution, and persistence.
func BenchmarkBuildTerminals(b *testing.B) {
	for _, load := range collectorLoads {
		b.Run(load.String(), func(b *testing.B) {
			monitor := &Monitor{store: openBenchStore(b), logger: log.New(io.Discard, "", 0)}
			arp, matcher := load.arp(), load.matcher()
			tables := [][]routeros.FirewallConnection{load.table(0), load.table(1), load.table(2), load.table(3)}
			now := time.Unix(1_700_000_000, 0).UTC()
			run := func(poll int) {
				if _, _, err := monitor.buildTerminals(context.Background(), now.Add(time.Duration(poll)*5*time.Second), benchCIDRs, nil, nil, arp, nil, tables[poll%len(tables)], nil, matcher); err != nil {
					b.Fatal(err)
				}
			}
			run(0)
			b.ReportAllocs()
			poll := 1
			for b.Loop() {
				run(poll)
				poll++
			}
		})
	}
}

// BenchmarkTerminalRateProjection covers the once-per-second path while the
// terminal page is open.
func BenchmarkTerminalRateProjection(b *testing.B) {
	for _, load := range collectorLoads {
		b.Run(load.String(), func(b *testing.B) {
			monitor := &Monitor{store: openBenchStore(b), logger: log.New(io.Discard, "", 0)}
			matcher, table := load.matcher(), load.table(1)
			_, details, err := monitor.buildTerminals(context.Background(), time.Unix(1_700_000_000, 0).UTC(), benchCIDRs, nil, nil, load.arp(), nil, table, nil, matcher)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				refreshTerminalRateProjection(cloneTerminalDetails(details), benchCIDRs, nil, matcher, table, nil, time.Unix(1_700_000_001, 0))
			}
		})
	}
}

// BenchmarkTrafficHistory covers the overview chart request at each window,
// with a day of 5-second samples for 20 interfaces of which 2 are selected.
func BenchmarkTrafficHistory(b *testing.B) {
	storage := openBenchStore(b)
	end := time.Unix(1_700_000_000, 0).UTC()
	samples := make([]store.InterfaceSample, 20)
	for index := range samples {
		samples[index] = store.InterfaceSample{Name: "ether" + strconv.Itoa(index), DownloadBps: float64(index) * 1e6, UploadBps: 1e6}
	}
	for at := end.Add(-24 * time.Hour); at.Before(end); at = at.Add(5 * time.Second) {
		if err := storage.SaveInterfaceSamples(context.Background(), at, samples); err != nil {
			b.Fatal(err)
		}
	}
	monitor := &Monitor{store: storage, trafficScope: trafficScope{Interfaces: []TrafficInterface{{Name: "ether1"}, {Name: "ether2"}}}}
	for _, window := range []struct {
		name         string
		span, bucket time.Duration
	}{{"5m", 5 * time.Minute, time.Second}, {"1h", time.Hour, 10 * time.Second}, {"24h", 24 * time.Hour, 4 * time.Minute}} {
		b.Run(window.name, func(b *testing.B) {
			var result []model.RateSample
			b.ReportAllocs()
			for b.Loop() {
				var err error
				if result, err = monitor.TrafficHistory(context.Background(), end, window.span, window.bucket); err != nil {
					b.Fatal(err)
				}
			}
			if len(result) == 0 {
				b.Fatal("no samples")
			}
		})
	}
}
