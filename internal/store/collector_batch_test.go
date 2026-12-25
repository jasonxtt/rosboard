package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

// The totals must match the plain definition: every connection contributes the
// growth of each counter since the previous snapshot it appeared in.
func TestApplyTerminalRuntimeAccountsRandomTraffic(t *testing.T) {
	storage, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	device, err := storage.OpenDevice("edge")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	random := rand.New(rand.NewPCG(3, 4))
	at := time.Unix(1_700_000_000, 0).UTC()

	terminals := make([]TerminalSnapshot, 6)
	presence := make([]TerminalPresence, len(terminals))
	for index := range terminals {
		id := fmt.Sprintf("mac:%d", index)
		terminals[index] = TerminalSnapshot{ID: id, DisplayName: id, SeenAt: at}
		presence[index] = TerminalPresence{ID: id, State: "online", SeenAt: at}
	}
	if _, err := device.ApplyTerminalMetadata(ctx, nil, terminals); err != nil {
		t.Fatal(err)
	}

	type counters struct{ upload, download int64 }
	previous := map[string]counters{}
	want := map[string]counters{}
	for range 60 {
		// Longer than the touch interval at times, so both write paths run.
		at = at.Add(time.Duration(1+random.IntN(40)) * time.Minute)
		var snapshots []ConnectionSnapshot
		for connection := range 40 {
			if random.IntN(3) == 0 {
				continue
			}
			key := fmt.Sprintf("ipv4|*%d", connection)
			current := previous[key]
			switch random.IntN(4) {
			case 0:
				current.upload += random.Int64N(1000)
			case 1:
				current.download += random.Int64N(1000)
			case 2:
				current = counters{random.Int64N(50), random.Int64N(50)} // key reused
			}
			terminal := terminals[connection%len(terminals)].ID
			if random.IntN(10) == 0 {
				terminal = terminals[random.IntN(len(terminals))].ID
			}
			if before, seen := previous[key]; seen {
				total := want[terminal]
				total.upload += max(0, current.upload-before.upload)
				total.download += max(0, current.download-before.download)
				want[terminal] = total
			}
			previous[key] = current
			snapshots = append(snapshots, ConnectionSnapshot{Key: key, TerminalID: terminal, UploadBytes: current.upload, DownloadBytes: current.download, SeenAt: at})
		}
		totals, err := device.ApplyTerminalRuntime(ctx, presence, snapshots)
		if err != nil {
			t.Fatal(err)
		}
		for id, expected := range want {
			if totals[id].UploadBytes != expected.upload || totals[id].DownloadBytes != expected.download {
				t.Fatalf("%s totals = %d/%d, want %d/%d", id, totals[id].UploadBytes, totals[id].DownloadBytes, expected.upload, expected.download)
			}
		}
	}
}

// A connection that is open but idle must keep its baseline through retention.
func TestIdleConnectionKeepsItsBaseline(t *testing.T) {
	storage, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	ctx := context.Background()
	at := time.Unix(1_700_000_000, 0).UTC()
	if _, err := storage.ApplyTerminalMetadata(ctx, nil, []TerminalSnapshot{{ID: "mac:a", DisplayName: "a", SeenAt: at}}); err != nil {
		t.Fatal(err)
	}
	apply := func(upload int64) TerminalTotal {
		t.Helper()
		totals, err := storage.ApplyTerminalRuntime(ctx, []TerminalPresence{{ID: "mac:a", State: "online", SeenAt: at}}, []ConnectionSnapshot{{Key: "c", TerminalID: "mac:a", UploadBytes: upload, SeenAt: at}})
		if err != nil {
			t.Fatal(err)
		}
		return totals["mac:a"]
	}
	apply(100)
	for range 6 * 60 {
		at = at.Add(time.Minute)
		apply(100)
		if err := storage.PruneMonitoringState(ctx, time.Time{}, at.Add(-2*time.Hour), time.Time{}, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	at = at.Add(time.Minute)
	if total := apply(350); total.UploadBytes != 250 {
		t.Fatalf("idle connection lost its baseline: upload = %d, want 250", total.UploadBytes)
	}
}

// Merge sources may survive in only one table; none of them may be skipped.
func TestKnownTerminalIDsCoversEveryMergedTable(t *testing.T) {
	storage, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	ctx := context.Background()
	if _, err := storage.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	merges := []TerminalMerge{{FromID: "absent", ToID: "mac:a"}}
	for table, statement := range map[string]string{
		"terminals":  `INSERT INTO terminals (device_id, id, display_name, tracking_since, last_seen) VALUES ('default', ?, '', 1, 1)`,
		"totals":     `INSERT INTO terminal_totals (device_id, terminal_id, upload_bytes, download_bytes, tracking_since, updated_at) VALUES ('default', ?, 1, 1, 1, 1)`,
		"addresses":  `INSERT INTO terminal_addresses (device_id, terminal_id, family, address, last_seen) VALUES ('default', ?, 'ipv4', '10.0.0.1', 1)`,
		"connection": `INSERT INTO connection_state (device_id, conn_key, terminal_id, upload_bytes, download_bytes, last_seen) VALUES ('default', 'c', ?, 1, 1, 1)`,
		"access":     `INSERT INTO access_rule_members (device_id, rule_id, terminal_id, binding, pinned_ipv4_json, pinned_ipv6_json) VALUES ('default', 'r', ?, 'dynamic', '[]', '[]')`,
		"routing":    `INSERT INTO policy_v2_routing_rule_members (rule_id, terminal_id, binding, anchor_mac, pinned_ipv4_json, pinned_ipv6_json, last_ipv4_json, last_ipv6_json) VALUES ('r', ?, 'dynamic', '', '[]', '[]', '[]', '[]')`,
	} {
		if _, err := storage.db.Exec(statement, "addr:"+table); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		merges = append(merges, TerminalMerge{FromID: "addr:" + table, ToID: "mac:a"})
	}
	tx, err := storage.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	known, err := storage.knownTerminalIDsTx(ctx, tx, merges)
	if err != nil {
		t.Fatal(err)
	}
	for _, merge := range merges[1:] {
		if !known[merge.FromID] {
			t.Errorf("%s would not be merged", merge.FromID)
		}
	}
	if known["absent"] || len(known) != len(merges)-1 {
		t.Fatalf("unexpected merge sources: %v", known)
	}
}
