package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"rosboard/internal/accesscontrol"
	"rosboard/internal/policyv2"
)

func (s *Store) initRoutingRuleSchema() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS policy_v2_schema_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS policy_v2_routing_rules (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    action TEXT NOT NULL DEFAULT 'egress',
    egress_id TEXT REFERENCES policy_v2_egresses(id) ON DELETE RESTRICT,
    subject_mode TEXT NOT NULL,
    source_scope_json TEXT DEFAULT NULL,
    ingress_interface_lists_json TEXT NOT NULL DEFAULT '[]',
    ingress_interfaces_json TEXT NOT NULL DEFAULT '[]',
    target_scope TEXT NOT NULL DEFAULT 'targets',
    internet_interfaces_json TEXT NOT NULL DEFAULT '[]',
    schedule_json TEXT NOT NULL DEFAULT '{"mode":"always","windows":[]}',
    priority INTEGER NOT NULL,
    enabled INTEGER NOT NULL,
    include_keyword_domains INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS policy_v2_routing_rules_egress_idx ON policy_v2_routing_rules(egress_id);
CREATE TABLE IF NOT EXISTS policy_v2_routing_rule_targets (
    rule_id TEXT NOT NULL REFERENCES policy_v2_routing_rules(id) ON DELETE CASCADE,
    target_id TEXT NOT NULL REFERENCES policy_v2_sources(id) ON DELETE RESTRICT,
    position INTEGER NOT NULL,
    PRIMARY KEY (rule_id, target_id)
);
CREATE INDEX IF NOT EXISTS policy_v2_routing_rule_targets_target_idx ON policy_v2_routing_rule_targets(target_id);
CREATE TABLE IF NOT EXISTS policy_v2_routing_rule_members (
    rule_id TEXT NOT NULL REFERENCES policy_v2_routing_rules(id) ON DELETE CASCADE,
    terminal_id TEXT NOT NULL,
    binding TEXT NOT NULL,
    anchor_mac TEXT NOT NULL,
    pinned_ipv4_json TEXT NOT NULL,
    pinned_ipv6_json TEXT NOT NULL,
    last_ipv4_json TEXT NOT NULL,
    last_ipv6_json TEXT NOT NULL,
    PRIMARY KEY (rule_id, terminal_id)
);
CREATE TABLE IF NOT EXISTS policy_v2_routing_rule_prefixes (
    rule_id TEXT NOT NULL REFERENCES policy_v2_routing_rules(id) ON DELETE CASCADE,
    prefix TEXT NOT NULL,
    position INTEGER NOT NULL,
    PRIMARY KEY (rule_id, prefix)
);`)
	if err != nil {
		return fmt.Errorf("init routing rule schema: %w", err)
	}
	for _, migration := range []struct {
		sql   string
		label string
	}{
		{`ALTER TABLE policy_v2_routing_rules ADD COLUMN ingress_interface_lists_json TEXT NOT NULL DEFAULT '[]'`, "ingress interface lists"},
		{`ALTER TABLE policy_v2_routing_rules ADD COLUMN ingress_interfaces_json TEXT NOT NULL DEFAULT '[]'`, "ingress interfaces"},
		{`ALTER TABLE policy_v2_routing_rules ADD COLUMN source_scope_json TEXT DEFAULT NULL`, "source scope"},
		{`ALTER TABLE policy_v2_routing_rules ADD COLUMN include_keyword_domains INTEGER NOT NULL DEFAULT 0`, "keyword option"},
		{`ALTER TABLE policy_v2_routing_rules ADD COLUMN action TEXT NOT NULL DEFAULT 'egress'`, "action"},
		{`ALTER TABLE policy_v2_routing_rules ADD COLUMN target_scope TEXT NOT NULL DEFAULT 'targets'`, "target scope"},
		{`ALTER TABLE policy_v2_routing_rules ADD COLUMN internet_interfaces_json TEXT NOT NULL DEFAULT '[]'`, "internet interfaces"},
		{`ALTER TABLE policy_v2_routing_rules ADD COLUMN schedule_json TEXT NOT NULL DEFAULT '{"mode":"always","windows":[]}'`, "schedule"},
	} {
		if _, err := s.db.Exec(migration.sql); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("add routing rule %s: %w", migration.label, err)
		}
	}
	if err := s.ensureRoutingRulesNullableEgressID(); err != nil {
		return err
	}
	return nil
}

// ensureRoutingRulesNullableEgressID upgrades legacy schemas where
// policy_v2_routing_rules.egress_id had a NOT NULL constraint so direct/block
// rules can store NULL while egress rules keep the foreign-key constraint.
func (s *Store) ensureRoutingRulesNullableEgressID() error {
	ctx := context.Background()
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info('policy_v2_routing_rules')`)
	if err != nil {
		return fmt.Errorf("inspect routing rules schema: %w", err)
	}
	egressNotNull := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var defaultVal sql.NullString
		var pk int
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); scanErr != nil {
			rows.Close()
			return fmt.Errorf("scan routing rules schema: %w", scanErr)
		}
		if name == "egress_id" && notNull != 0 {
			egressNotNull = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !egressNotNull {
		return nil
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn for routing rules upgrade: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return fmt.Errorf("disable foreign keys for routing rules upgrade: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`) }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin routing rules table upgrade: %w", err)
	}
	defer tx.Rollback()
	statements := []string{
		`CREATE TABLE policy_v2_routing_rules_new (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    action TEXT NOT NULL DEFAULT 'egress',
    egress_id TEXT REFERENCES policy_v2_egresses(id) ON DELETE RESTRICT,
    subject_mode TEXT NOT NULL,
    source_scope_json TEXT DEFAULT NULL,
    ingress_interface_lists_json TEXT NOT NULL DEFAULT '[]',
    ingress_interfaces_json TEXT NOT NULL DEFAULT '[]',
    target_scope TEXT NOT NULL DEFAULT 'targets',
    internet_interfaces_json TEXT NOT NULL DEFAULT '[]',
    schedule_json TEXT NOT NULL DEFAULT '{"mode":"always","windows":[]}',
    priority INTEGER NOT NULL,
    enabled INTEGER NOT NULL,
    include_keyword_domains INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
)`,
		`INSERT INTO policy_v2_routing_rules_new (id, name, action, egress_id, subject_mode, source_scope_json, ingress_interface_lists_json, ingress_interfaces_json, target_scope, internet_interfaces_json, schedule_json, priority, enabled, include_keyword_domains, revision, created_at, updated_at)
SELECT id, name,
    CASE WHEN trim(action) = '' THEN 'egress' ELSE action END,
    CASE WHEN trim(egress_id) = '' THEN NULL ELSE egress_id END,
    subject_mode, source_scope_json, ingress_interface_lists_json, ingress_interfaces_json,
    CASE WHEN trim(target_scope) = '' THEN 'targets' ELSE target_scope END,
    CASE WHEN trim(internet_interfaces_json) = '' THEN '[]' ELSE internet_interfaces_json END,
    CASE WHEN trim(schedule_json) = '' THEN '{"mode":"always","windows":[]}' ELSE schedule_json END,
    priority, enabled, include_keyword_domains, revision, created_at, updated_at
FROM policy_v2_routing_rules`,
		`DROP TABLE policy_v2_routing_rules`,
		`ALTER TABLE policy_v2_routing_rules_new RENAME TO policy_v2_routing_rules`,
		`CREATE INDEX IF NOT EXISTS policy_v2_routing_rules_egress_idx ON policy_v2_routing_rules(egress_id)`,
	}
	for _, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("upgrade routing rules table: %w", err)
		}
	}
	fkRows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("check foreign keys after routing rules upgrade: %w", err)
	}
	hasFKViolation := fkRows.Next()
	fkRows.Close()
	if hasFKViolation {
		return errors.New("foreign key violation during policy_v2_routing_rules upgrade")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit routing rules table upgrade: %w", err)
	}
	return nil
}

func (r *PolicyRepository) EnsureRoutingRulesMigrated(ctx context.Context) error {
	return r.store.migrateLegacyRoutingRules(ctx)
}

func (r *PolicyRepository) UnifiedTrafficRulesMigrated(ctx context.Context) (bool, error) {
	return unifiedTrafficRulesMigratedDB(ctx, r.store.db)
}

func unifiedTrafficRulesMigratedDB(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var marker string
	err := db.QueryRowContext(ctx, `SELECT value FROM policy_v2_schema_meta WHERE key = ?`, policyv2.UnifiedTrafficRulesMigrationKey).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect unified traffic rules marker: %w", err)
	}
	return marker == policyv2.UnifiedTrafficRulesMigrationV1, nil
}

// EnsureUnifiedTrafficRulesMigrated converts legacy access_rules rows into
// unified policy_v2_routing_rules (action=block) once, placing them ahead of
// existing routing rules to preserve legacy Access-before-Routing precedence.
// Legacy access_* tables remain intact for emergency downgrade safety.
func (r *PolicyRepository) EnsureUnifiedTrafficRulesMigrated(ctx context.Context) error {
	migrated, err := r.UnifiedTrafficRulesMigrated(ctx)
	if err != nil || migrated {
		return err
	}
	var accessCount int
	if err := r.store.db.QueryRowContext(ctx, `SELECT count(*) FROM access_rules WHERE device_id = ?`, r.store.deviceID).Scan(&accessCount); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return fmt.Errorf("inspect legacy access rules count: %w", err)
	}
	if accessCount == 0 {
		return nil
	}
	accessRepo := r.store.AccessRepository()
	if err := accessRepo.EnsureCanonicalAccessMigrated(ctx); err != nil {
		// Continue migrating canonical/disabled rules cleanly even if a legacy
		// OAF rule had unresolved app issues (already marked disabled).
		_ = err
	}
	accessRules, err := accessRepo.ListRules(ctx)
	if err != nil {
		return fmt.Errorf("list legacy access rules for migration: %w", err)
	}
	accessMembers, err := accessRepo.ListMembers(ctx)
	if err != nil {
		return fmt.Errorf("list legacy access members for migration: %w", err)
	}
	membersByRule := make(map[string][]accesscontrol.RuleMember, len(accessRules))
	for _, member := range accessMembers {
		membersByRule[member.RuleID] = append(membersByRule[member.RuleID], member)
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin unified traffic rules migration: %w", err)
	}
	defer tx.Rollback()
	if already, checkErr := unifiedTrafficRulesMigratedDB(ctx, tx); checkErr != nil {
		return checkErr
	} else if already {
		return nil
	}

	// Read existing routing rules so we can shift them after migrated access
	// rules in a clean 10-step priority sequence.
	existingRows, err := tx.QueryContext(ctx, `SELECT id FROM policy_v2_routing_rules ORDER BY priority, name, id`)
	if err != nil {
		return fmt.Errorf("list existing routing rules during unified migration: %w", err)
	}
	existingIDs := make([]string, 0)
	for existingRows.Next() {
		var id string
		if err := existingRows.Scan(&id); err != nil {
			existingRows.Close()
			return err
		}
		existingIDs = append(existingIDs, id)
	}
	if err := existingRows.Err(); err != nil {
		existingRows.Close()
		return err
	}
	if err := existingRows.Close(); err != nil {
		return err
	}

	now := time.Now().UTC()
	nextPriority := 10
	for _, rule := range accessRules {
		ruleID := "access-migrated:" + rule.ID
		targetScope := policyv2.RuleTargetScopeTargets
		enabled := rule.Enabled
		targetIDs := make([]string, 0, len(rule.TargetListIDs))
		if rule.TargetScope == accesscontrol.TargetScopeInternet {
			targetScope = policyv2.RuleTargetScopeInternet
		} else {
			for _, targetID := range rule.TargetListIDs {
				var exists int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM policy_v2_sources WHERE id = ?`, targetID).Scan(&exists); err != nil {
					return err
				}
				if exists > 0 {
					targetIDs = append(targetIDs, targetID)
				}
			}
			if len(targetIDs) == 0 {
				// Non-canonical or orphaned disabled legacy rule: keep disabled
				// with internet scope fallback only if no targets remain, or skip
				// completely if it was already broken.
				if !enabled {
					continue
				}
				enabled = false
				targetScope = policyv2.RuleTargetScopeInternet
			}
		}
		members := membersByRule[rule.ID]
		prefixes := append([]string(nil), rule.Subject.Prefixes...)
		subjectMode := rule.Subject.Mode
		if strings.TrimSpace(subjectMode) == "" {
			subjectMode = policyv2.SubjectModeSelected
		}
		var sourceScope *policyv2.RoutingSourceScope
		switch subjectMode {
		case policyv2.SubjectModeAll:
			sourceScope = &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceAll}
		default:
			subjectMode = policyv2.SubjectModeSelected
			switch {
			case len(members) > 0 && len(prefixes) == 0:
				sourceScope = &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceDevice}
			case len(members) == 0 && len(prefixes) > 0:
				sourceScope = &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceIP}
			}
		}
		sourceScopeJSON, err := marshalRoutingSourceScope(sourceScope)
		if err != nil {
			return fmt.Errorf("marshal migrated access rule %s source scope: %w", rule.ID, err)
		}
		scheduleJSON, err := marshalRuleSchedule(rule.Schedule)
		if err != nil {
			scheduleJSON = defaultAccessScheduleJSON
		}
		createdAt := rule.CreatedAt
		if createdAt.IsZero() {
			createdAt = now
		}
		updatedAt := rule.UpdatedAt
		if updatedAt.IsZero() {
			updatedAt = now
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO policy_v2_routing_rules (id, name, action, egress_id, subject_mode, source_scope_json, ingress_interface_lists_json, ingress_interfaces_json, target_scope, schedule_json, priority, enabled, include_keyword_domains, revision, created_at, updated_at) VALUES (?, ?, ?, NULL, ?, ?, '[]', '[]', ?, ?, ?, ?, 0, 1, ?, ?)`,
			ruleID, rule.Name, policyv2.RuleActionBlock, subjectMode, sourceScopeJSON, targetScope, scheduleJSON, nextPriority, boolToInt(enabled), unixTime(createdAt), unixTime(updatedAt)); err != nil {
			return fmt.Errorf("insert migrated access rule %s: %w", rule.ID, err)
		}
		for position, targetID := range targetIDs {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO policy_v2_routing_rule_targets (rule_id, target_id, position) VALUES (?, ?, ?)`, ruleID, targetID, position); err != nil {
				return fmt.Errorf("insert migrated access target for %s: %w", rule.ID, err)
			}
		}
		for _, member := range members {
			pinnedIPv4, _ := json.Marshal(nonNilStrings(member.PinnedIPv4))
			pinnedIPv6, _ := json.Marshal(nonNilStrings(member.PinnedIPv6))
			lastIPv4, _ := json.Marshal(nonNilStrings(member.LastIPv4))
			lastIPv6, _ := json.Marshal(nonNilStrings(member.LastIPv6))
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO policy_v2_routing_rule_members (rule_id, terminal_id, binding, anchor_mac, pinned_ipv4_json, pinned_ipv6_json, last_ipv4_json, last_ipv6_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				ruleID, member.TerminalID, member.Binding, member.AnchorMAC, string(pinnedIPv4), string(pinnedIPv6), string(lastIPv4), string(lastIPv6)); err != nil {
				return fmt.Errorf("insert migrated access member for %s: %w", rule.ID, err)
			}
		}
		for position, prefix := range prefixes {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO policy_v2_routing_rule_prefixes (rule_id, prefix, position) VALUES (?, ?, ?)`, ruleID, prefix, position); err != nil {
				return fmt.Errorf("insert migrated access prefix for %s: %w", rule.ID, err)
			}
		}
		nextPriority += 10
	}

	// Re-number pre-existing routing rules right after migrated access rules
	// so priorities stay strictly ordered and collision-free.
	for _, id := range existingIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE policy_v2_routing_rules SET priority = ? WHERE id = ?`, nextPriority, id); err != nil {
			return fmt.Errorf("shift existing routing rule %s priority: %w", id, err)
		}
		nextPriority += 10
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_schema_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, policyv2.RoutingRuleAuthorityKey, policyv2.RoutingRuleAuthorityV1); err != nil {
		return fmt.Errorf("write routing authority for unified migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_schema_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, policyv2.UnifiedTrafficRulesMigrationKey, policyv2.UnifiedTrafficRulesMigrationV1); err != nil {
		return fmt.Errorf("write unified traffic rules migration marker: %w", err)
	}
	if err := bumpDesiredRevision(ctx, tx); err != nil {
		return fmt.Errorf("bump desired revision for unified migration: %w", err)
	}
	return tx.Commit()
}

func (r *PolicyRepository) RoutingAuthority(ctx context.Context) (string, error) {
	var value string
	err := r.store.db.QueryRowContext(ctx, `SELECT value FROM policy_v2_schema_meta WHERE key = ?`, policyv2.RoutingRuleAuthorityKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read routing rule authority: %w", err)
	}
	return value, nil
}

// migrateLegacyRoutingRules converts the old Source.EgressID relation once.
// It intentionally leaves the marker absent on a brand-new empty database so
// fixture code can still populate legacy rows before the first desired build.
func (s *Store) migrateLegacyRoutingRules(ctx context.Context) error {
	var marker string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM policy_v2_schema_meta WHERE key = ?`, policyv2.RoutingRuleAuthorityKey).Scan(&marker)
	if err == nil {
		if marker != policyv2.RoutingRuleAuthorityV1 {
			return fmt.Errorf("unsupported routing rule authority %q", marker)
		}
		return s.migrateRoutingRuleTypedSources(ctx)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("inspect routing rule authority: %w", err)
	}
	var legacyCount int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM policy_v2_sources WHERE trim(egress_id) <> ''`).Scan(&legacyCount); err != nil {
		return fmt.Errorf("inspect legacy routing associations: %w", err)
	}
	if legacyCount == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin routing rule migration: %w", err)
	}
	defer tx.Rollback()
	var transactionMarker string
	err = tx.QueryRowContext(ctx, `SELECT value FROM policy_v2_schema_meta WHERE key = ?`, policyv2.RoutingRuleAuthorityKey).Scan(&transactionMarker)
	if err == nil {
		if transactionMarker != policyv2.RoutingRuleAuthorityV1 {
			return fmt.Errorf("unsupported routing rule authority %q", transactionMarker)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("recheck routing rule authority: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
SELECT e.id, e.name, e.priority
FROM policy_v2_egresses e
JOIN policy_v2_sources s ON s.egress_id = e.id
WHERE e.pending_delete = 0 AND s.pending_delete = 0
GROUP BY e.id, e.name, e.priority
ORDER BY e.priority, e.name, e.id`)
	if err != nil {
		return fmt.Errorf("list legacy routing egresses: %w", err)
	}
	type legacyEgress struct {
		id       string
		name     string
		priority int
	}
	egresses := make([]legacyEgress, 0)
	for rows.Next() {
		var egress legacyEgress
		if err := rows.Scan(&egress.id, &egress.name, &egress.priority); err != nil {
			rows.Close()
			return fmt.Errorf("scan legacy routing egress: %w", err)
		}
		egresses = append(egresses, egress)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read legacy routing egresses: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy routing egresses: %w", err)
	}
	now := unixTime(time.Now().UTC())
	for _, egress := range egresses {
		ruleID := "routing-rule:legacy-egress:" + egress.id
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO policy_v2_routing_rules (id, name, egress_id, subject_mode, ingress_interface_lists_json, ingress_interfaces_json, priority, enabled, revision, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?)`, ruleID, egress.name, egress.id, policyv2.SubjectModeAll, "[]", "[]", egress.priority, now, now); err != nil {
			return fmt.Errorf("insert migrated routing rule %s: %w", ruleID, err)
		}
		targetRows, err := tx.QueryContext(ctx, `SELECT id FROM policy_v2_sources WHERE egress_id = ? AND pending_delete = 0 ORDER BY id`, egress.id)
		if err != nil {
			return fmt.Errorf("list migrated targets for %s: %w", egress.id, err)
		}
		position := 0
		for targetRows.Next() {
			var targetID string
			if err := targetRows.Scan(&targetID); err != nil {
				targetRows.Close()
				return fmt.Errorf("scan migrated target for %s: %w", egress.id, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO policy_v2_routing_rule_targets (rule_id, target_id, position) VALUES (?, ?, ?)`, ruleID, targetID, position); err != nil {
				targetRows.Close()
				return fmt.Errorf("insert migrated target for %s: %w", egress.id, err)
			}
			position++
		}
		if err := targetRows.Err(); err != nil {
			targetRows.Close()
			return fmt.Errorf("read migrated targets for %s: %w", egress.id, err)
		}
		if err := targetRows.Close(); err != nil {
			return fmt.Errorf("close migrated targets for %s: %w", egress.id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE policy_v2_sources SET egress_id = '' WHERE trim(egress_id) <> ''`); err != nil {
		return fmt.Errorf("clear legacy routing associations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_schema_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, policyv2.RoutingRuleAuthorityKey, policyv2.RoutingRuleAuthorityV1); err != nil {
		return fmt.Errorf("write routing rule authority: %w", err)
	}
	if err := bumpDesiredRevision(ctx, tx); err != nil {
		return fmt.Errorf("bump desired revision for routing migration: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit routing rule migration: %w", err)
	}
	return s.migrateRoutingRuleTypedSources(ctx)
}

// migrateRoutingRuleTypedSources runs the post-authority migrations in order:
// first the legacy ingress copy, then the typed source-scope upgrade.
func (s *Store) migrateRoutingRuleTypedSources(ctx context.Context) error {
	if err := s.migrateRoutingRuleIngress(ctx); err != nil {
		return err
	}
	return s.migrateRoutingRuleSourceScope(ctx)
}

// migrateRoutingRuleIngress copies the former device-global scope into the
// all/excluded rules exactly once. Selected rules intentionally remain
// source-only and receive no ingress constraint.
func (s *Store) migrateRoutingRuleIngress(ctx context.Context) error {
	var marker string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM policy_v2_schema_meta WHERE key = 'routing_rule_ingress_migrated'`).Scan(&marker)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("inspect routing rule ingress migration: %w", err)
	}
	var payload string
	if err := s.db.QueryRowContext(ctx, `SELECT lan_scope_json FROM policy_v2_device_state WHERE id = 1`).Scan(&payload); err != nil {
		return err
	}
	scope, parseErr := policyv2.ParseTrafficIngressScope([]byte(payload))
	if parseErr != nil {
		scope = policyv2.TrafficIngressScope{}
	}
	lists, _ := json.Marshal(scope.InterfaceLists)
	interfaces, _ := json.Marshal(scope.Interfaces)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE policy_v2_routing_rules SET ingress_interface_lists_json = ?, ingress_interfaces_json = ? WHERE subject_mode IN (?, ?) AND ingress_interface_lists_json = '[]' AND ingress_interfaces_json = '[]'`, string(lists), string(interfaces), policyv2.SubjectModeAll, policyv2.SubjectModeExcluded); err != nil {
		return fmt.Errorf("migrate routing rule ingress: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_schema_meta (key, value) VALUES ('routing_rule_ingress_migrated', 'v1')`); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateRoutingRuleSourceScope upgrades legacy Subject+Ingress rows to the
// typed source scope exactly once. The mapping preserves the compiled
// semantics of each row:
//
//	all + ingress                   -> interface source over the same selectors
//	excluded with prefixes only     -> interface source with excluded addresses
//	selected with terminals only    -> device source
//	selected with prefixes only     -> ip source
//
// Mixed selected rows, member-based exclusions and ingress-less all rows keep
// the legacy representation and stay editable through the legacy
// compatibility path.
func (s *Store) migrateRoutingRuleSourceScope(ctx context.Context) error {
	var marker string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM policy_v2_schema_meta WHERE key = 'routing_rule_source_scope_migrated'`).Scan(&marker)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("inspect routing rule source scope migration: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.id, r.subject_mode, r.ingress_interface_lists_json, r.ingress_interfaces_json,
		(SELECT count(*) FROM policy_v2_routing_rule_members m WHERE m.rule_id = r.id),
		(SELECT count(*) FROM policy_v2_routing_rule_prefixes p WHERE p.rule_id = r.id)
		FROM policy_v2_routing_rules r WHERE r.source_scope_json IS NULL OR trim(r.source_scope_json) = ''`)
	if err != nil {
		return fmt.Errorf("list legacy routing rules for source scope migration: %w", err)
	}
	type legacySourceRow struct {
		id            string
		subjectMode   string
		ingressLists  string
		ingressIfaces string
		memberCount   int
		prefixCount   int
	}
	legacy := make([]legacySourceRow, 0)
	for rows.Next() {
		var row legacySourceRow
		if err := rows.Scan(&row.id, &row.subjectMode, &row.ingressLists, &row.ingressIfaces, &row.memberCount, &row.prefixCount); err != nil {
			rows.Close()
			return fmt.Errorf("scan legacy routing rule for source scope migration: %w", err)
		}
		legacy = append(legacy, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read legacy routing rules for source scope migration: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy routing rules for source scope migration: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, row := range legacy {
		var scope *policyv2.RoutingSourceScope
		switch row.subjectMode {
		case policyv2.SubjectModeAll:
			ingress := decodeTrafficIngressScope(row.ingressLists, row.ingressIfaces)
			if !policyv2.HasTrafficIngress(ingress) {
				break
			}
			scope = &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceInterface, Interfaces: ingress.Interfaces, InterfaceLists: ingress.InterfaceLists}
		case policyv2.SubjectModeExcluded:
			if row.memberCount > 0 || row.prefixCount == 0 {
				break
			}
			ingress := decodeTrafficIngressScope(row.ingressLists, row.ingressIfaces)
			if !policyv2.HasTrafficIngress(ingress) {
				break
			}
			prefixes, err := s.routingRulePrefixesForMigration(ctx, tx, row.id)
			if err != nil {
				return err
			}
			scope = &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceInterface, Interfaces: ingress.Interfaces, InterfaceLists: ingress.InterfaceLists, ExcludePrefixes: prefixes}
		case policyv2.SubjectModeSelected:
			switch {
			case row.memberCount > 0 && row.prefixCount == 0:
				scope = &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceDevice}
			case row.memberCount == 0 && row.prefixCount > 0:
				scope = &policyv2.RoutingSourceScope{Kind: policyv2.RoutingSourceIP}
			}
		}
		if scope == nil {
			continue
		}
		payload, err := marshalRoutingSourceScope(scope)
		if err != nil {
			return fmt.Errorf("migrate routing rule %s source scope: %w", row.id, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE policy_v2_routing_rules SET source_scope_json = ? WHERE id = ?`, payload, row.id); err != nil {
			return fmt.Errorf("write migrated source scope for %s: %w", row.id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_schema_meta (key, value) VALUES ('routing_rule_source_scope_migrated', 'v1')`); err != nil {
		return err
	}
	// The conversion is semantics-preserving, so in-flight plans stay valid:
	// their pre-compiled operations still match the legacy compile output and
	// the next generated plan converges to the typed-source shape.
	return tx.Commit()
}

func (s *Store) routingRulePrefixesForMigration(ctx context.Context, tx *sql.Tx, ruleID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT prefix FROM policy_v2_routing_rule_prefixes WHERE rule_id = ? ORDER BY position`, ruleID)
	if err != nil {
		return nil, fmt.Errorf("read routing rule prefixes for %s: %w", ruleID, err)
	}
	defer rows.Close()
	result := make([]string, 0)
	for rows.Next() {
		var prefix string
		if err := rows.Scan(&prefix); err != nil {
			return nil, fmt.Errorf("scan routing rule prefix for %s: %w", ruleID, err)
		}
		result = append(result, prefix)
	}
	return result, rows.Err()
}

func (r *PolicyRepository) ListRoutingRules(ctx context.Context) ([]policyv2.RoutingRule, error) {
	if err := r.EnsureRoutingRulesMigrated(ctx); err != nil {
		return nil, err
	}
	rows, err := r.store.db.QueryContext(ctx, `SELECT id, name, action, egress_id, subject_mode, source_scope_json, ingress_interface_lists_json, ingress_interfaces_json, target_scope, internet_interfaces_json, schedule_json, priority, enabled, include_keyword_domains, revision, created_at, updated_at FROM policy_v2_routing_rules ORDER BY priority, name, id`)
	if err != nil {
		return nil, fmt.Errorf("list routing rules: %w", err)
	}
	result := make([]policyv2.RoutingRule, 0)
	for rows.Next() {
		var rule policyv2.RoutingRule
		var enabled, includeKeywordDomains int
		var egressID, sourceScopeJSON sql.NullString
		var ingressLists, ingressInterfaces, internetInterfacesJSON, scheduleJSON string
		var createdAt, updatedAt int64
		if err := rows.Scan(&rule.ID, &rule.Name, &rule.Action, &egressID, &rule.Subject.Mode, &sourceScopeJSON, &ingressLists, &ingressInterfaces, &rule.TargetScope, &internetInterfacesJSON, &scheduleJSON, &rule.Priority, &enabled, &includeKeywordDomains, &rule.Revision, &createdAt, &updatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan routing rule: %w", err)
		}
		rule.Action = rule.EffectiveAction()
		rule.TargetScope = rule.EffectiveTargetScope()
		rule.InternetInterfaces = decodeStringSlice(internetInterfacesJSON)
		rule.EgressID = egressID.String
		rule.Schedule = decodeRuleSchedule(scheduleJSON)
		rule.SourceScope, err = decodeRoutingSourceScope(sourceScopeJSON)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("decode routing rule source scope: %w", err)
		}
		rule.Enabled = enabled != 0
		rule.IncludeKeywordDomains = includeKeywordDomains != 0
		rule.Ingress = decodeTrafficIngressScope(ingressLists, ingressInterfaces)
		rule.CreatedAt, rule.UpdatedAt = timeFromUnix(createdAt), timeFromUnix(updatedAt)
		result = append(result, rule)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read routing rules: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close routing rules: %w", err)
	}
	for index := range result {
		rule := &result[index]
		rule.Subject.Members, err = r.listRoutingRuleMembers(ctx, rule.ID)
		if err != nil {
			return nil, err
		}
		rule.Subject.Prefixes, err = r.listRoutingRulePrefixes(ctx, rule.ID)
		if err != nil {
			return nil, err
		}
		rule.TargetListIDs, err = r.listRoutingRuleTargets(ctx, rule.ID)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (r *PolicyRepository) GetRoutingRule(ctx context.Context, id string) (policyv2.RoutingRule, error) {
	if err := r.EnsureRoutingRulesMigrated(ctx); err != nil {
		return policyv2.RoutingRule{}, err
	}
	var rule policyv2.RoutingRule
	var enabled, includeKeywordDomains int
	var egressID, sourceScopeJSON sql.NullString
	var ingressLists, ingressInterfaces, internetInterfacesJSON, scheduleJSON string
	var createdAt, updatedAt int64
	err := r.store.db.QueryRowContext(ctx, `SELECT id, name, action, egress_id, subject_mode, source_scope_json, ingress_interface_lists_json, ingress_interfaces_json, target_scope, internet_interfaces_json, schedule_json, priority, enabled, include_keyword_domains, revision, created_at, updated_at FROM policy_v2_routing_rules WHERE id = ?`, id).Scan(&rule.ID, &rule.Name, &rule.Action, &egressID, &rule.Subject.Mode, &sourceScopeJSON, &ingressLists, &ingressInterfaces, &rule.TargetScope, &internetInterfacesJSON, &scheduleJSON, &rule.Priority, &enabled, &includeKeywordDomains, &rule.Revision, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return policyv2.RoutingRule{}, policyv2.ErrRoutingRuleNotFound
	}
	if err != nil {
		return policyv2.RoutingRule{}, fmt.Errorf("get routing rule: %w", err)
	}
	rule.Action = rule.EffectiveAction()
	rule.TargetScope = rule.EffectiveTargetScope()
	rule.InternetInterfaces = decodeStringSlice(internetInterfacesJSON)
	rule.EgressID = egressID.String
	rule.Schedule = decodeRuleSchedule(scheduleJSON)
	rule.Enabled = enabled != 0
	rule.IncludeKeywordDomains = includeKeywordDomains != 0
	rule.SourceScope, err = decodeRoutingSourceScope(sourceScopeJSON)
	if err != nil {
		return policyv2.RoutingRule{}, fmt.Errorf("decode routing rule source scope: %w", err)
	}
	rule.Ingress = decodeTrafficIngressScope(ingressLists, ingressInterfaces)
	rule.CreatedAt, rule.UpdatedAt = timeFromUnix(createdAt), timeFromUnix(updatedAt)
	rule.Subject.Members, err = r.listRoutingRuleMembers(ctx, id)
	if err != nil {
		return policyv2.RoutingRule{}, err
	}
	rule.Subject.Prefixes, err = r.listRoutingRulePrefixes(ctx, id)
	if err != nil {
		return policyv2.RoutingRule{}, err
	}
	rule.TargetListIDs, err = r.listRoutingRuleTargets(ctx, id)
	if err != nil {
		return policyv2.RoutingRule{}, err
	}
	return rule, nil
}

func (r *PolicyRepository) SaveRoutingRule(ctx context.Context, value policyv2.RoutingRule) (policyv2.RoutingRule, error) {
	var current *policyv2.RoutingRule
	if strings.TrimSpace(value.ID) != "" {
		loaded, loadErr := r.GetRoutingRule(ctx, value.ID)
		switch {
		case loadErr == nil:
			current = &loaded
		case !errors.Is(loadErr, policyv2.ErrRoutingRuleNotFound):
			return policyv2.RoutingRule{}, loadErr
		}
	}
	if (current == nil || current.SourceScope == nil) && (value.Subject.Mode == policyv2.SubjectModeAll || value.Subject.Mode == policyv2.SubjectModeExcluded) && !policyv2.HasTrafficIngress(value.Ingress) {
		// Accept the former global-ingress payload only at this compatibility
		// boundary; persisted rules are subsequently authoritative.
		if state, stateErr := r.GetDeviceState(ctx); stateErr == nil {
			if scope, scopeErr := policyv2.ParseTrafficIngressScope(state.TrafficIngress); scopeErr == nil && policyv2.HasTrafficIngress(scope) {
				value.Ingress = scope
			}
		}
	}
	value, err := policyv2.PrepareRoutingRuleWrite(value, current)
	if err != nil {
		return policyv2.RoutingRule{}, err
	}
	if err := r.EnsureRoutingRulesMigrated(ctx); err != nil {
		return policyv2.RoutingRule{}, err
	}
	value.Ingress = policyv2.NormalizeTrafficIngressScopeUnvalidated(value.Ingress)
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return policyv2.RoutingRule{}, err
	}
	defer tx.Rollback()
	var pending int
	if value.UsesEgress() {
		if err := tx.QueryRowContext(ctx, `SELECT pending_delete FROM policy_v2_egresses WHERE id = ?`, value.EgressID).Scan(&pending); errors.Is(err, sql.ErrNoRows) {
			return policyv2.RoutingRule{}, policyv2.ErrEgressNotFound
		} else if err != nil {
			return policyv2.RoutingRule{}, err
		} else if pending != 0 {
			return policyv2.RoutingRule{}, policyv2.ErrEgressNotFound
		}
	}
	for _, targetID := range value.TargetListIDs {
		if err := tx.QueryRowContext(ctx, `SELECT pending_delete FROM policy_v2_sources WHERE id = ?`, targetID).Scan(&pending); errors.Is(err, sql.ErrNoRows) {
			return policyv2.RoutingRule{}, policyv2.ErrTargetListNotFound
		} else if err != nil {
			return policyv2.RoutingRule{}, err
		} else if pending != 0 {
			return policyv2.RoutingRule{}, policyv2.ErrTargetListNotFound
		}
	}
	now := time.Now().UTC()
	var currentRevision, currentCreatedAt int64
	err = tx.QueryRowContext(ctx, `SELECT revision, created_at FROM policy_v2_routing_rules WHERE id = ?`, value.ID).Scan(&currentRevision, &currentCreatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if value.Revision != 0 {
			return policyv2.RoutingRule{}, policyv2.ErrRevisionStale
		}
		value.Revision = 1
		value.CreatedAt = now
	case err != nil:
		return policyv2.RoutingRule{}, err
	default:
		if value.Revision != currentRevision {
			return policyv2.RoutingRule{}, policyv2.ErrRevisionStale
		}
		value.Revision = currentRevision + 1
		value.CreatedAt = timeFromUnix(currentCreatedAt)
	}
	value.UpdatedAt = now
	ingressLists, _ := json.Marshal(value.Ingress.InterfaceLists)
	ingressInterfaces, _ := json.Marshal(value.Ingress.Interfaces)
	sourceScopeJSON, err := marshalRoutingSourceScope(value.SourceScope)
	if err != nil {
		return policyv2.RoutingRule{}, err
	}
	scheduleJSON, err := marshalRuleSchedule(value.Schedule)
	if err != nil {
		return policyv2.RoutingRule{}, err
	}
	internetInterfacesJSON, _ := json.Marshal(nonNilStrings(value.InternetInterfaces))
	if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_routing_rules (id, name, action, egress_id, subject_mode, source_scope_json, ingress_interface_lists_json, ingress_interfaces_json, target_scope, internet_interfaces_json, schedule_json, priority, enabled, include_keyword_domains, revision, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET name=excluded.name, action=excluded.action, egress_id=excluded.egress_id, subject_mode=excluded.subject_mode, source_scope_json=excluded.source_scope_json, ingress_interface_lists_json=excluded.ingress_interface_lists_json, ingress_interfaces_json=excluded.ingress_interfaces_json, target_scope=excluded.target_scope, internet_interfaces_json=excluded.internet_interfaces_json, schedule_json=excluded.schedule_json, priority=excluded.priority, enabled=excluded.enabled, include_keyword_domains=excluded.include_keyword_domains, revision=excluded.revision, updated_at=excluded.updated_at`, value.ID, value.Name, value.EffectiveAction(), nullableText(value.EgressID), value.Subject.Mode, sourceScopeJSON, string(ingressLists), string(ingressInterfaces), value.EffectiveTargetScope(), string(internetInterfacesJSON), scheduleJSON, value.Priority, boolToInt(value.Enabled), boolToInt(value.IncludeKeywordDomains), value.Revision, unixTime(value.CreatedAt), unixTime(value.UpdatedAt)); err != nil {
		return policyv2.RoutingRule{}, fmt.Errorf("save routing rule: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM policy_v2_routing_rule_targets WHERE rule_id = ?`, value.ID); err != nil {
		return policyv2.RoutingRule{}, err
	}
	for position, targetID := range value.TargetListIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_routing_rule_targets (rule_id, target_id, position) VALUES (?, ?, ?)`, value.ID, targetID, position); err != nil {
			return policyv2.RoutingRule{}, fmt.Errorf("save routing rule target: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM policy_v2_routing_rule_members WHERE rule_id = ?`, value.ID); err != nil {
		return policyv2.RoutingRule{}, err
	}
	for _, member := range value.Subject.Members {
		pinnedIPv4, _ := json.Marshal(nonNilStrings(member.PinnedIPv4))
		pinnedIPv6, _ := json.Marshal(nonNilStrings(member.PinnedIPv6))
		lastIPv4, _ := json.Marshal(nonNilStrings(member.LastIPv4))
		lastIPv6, _ := json.Marshal(nonNilStrings(member.LastIPv6))
		if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_routing_rule_members (rule_id, terminal_id, binding, anchor_mac, pinned_ipv4_json, pinned_ipv6_json, last_ipv4_json, last_ipv6_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, value.ID, member.TerminalID, member.Binding, member.AnchorMAC, string(pinnedIPv4), string(pinnedIPv6), string(lastIPv4), string(lastIPv6)); err != nil {
			return policyv2.RoutingRule{}, fmt.Errorf("save routing rule member: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM policy_v2_routing_rule_prefixes WHERE rule_id = ?`, value.ID); err != nil {
		return policyv2.RoutingRule{}, err
	}
	for position, prefix := range value.Subject.Prefixes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_routing_rule_prefixes (rule_id, prefix, position) VALUES (?, ?, ?)`, value.ID, prefix, position); err != nil {
			return policyv2.RoutingRule{}, fmt.Errorf("save routing rule prefix: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO policy_v2_schema_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, policyv2.RoutingRuleAuthorityKey, policyv2.RoutingRuleAuthorityV1); err != nil {
		return policyv2.RoutingRule{}, err
	}
	if err := bumpDesiredRevision(ctx, tx); err != nil {
		return policyv2.RoutingRule{}, err
	}
	if err := tx.Commit(); err != nil {
		return policyv2.RoutingRule{}, err
	}
	return value, nil
}

func (r *PolicyRepository) ReorderRoutingRules(ctx context.Context, ruleIDs []string) ([]policyv2.RoutingRule, error) {
	if err := r.EnsureRoutingRulesMigrated(ctx); err != nil {
		return nil, err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := reorderRoutingRulesTx(ctx, tx, ruleIDs, time.Now().UTC()); err != nil {
		return nil, err
	}
	if err := bumpDesiredRevision(ctx, tx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.ListRoutingRules(ctx)
}

func reorderRoutingRulesTx(ctx context.Context, tx *sql.Tx, ruleIDs []string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM policy_v2_routing_rules`)
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		existing[id] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(ruleIDs) != len(existing) {
		return errors.New("规则排序列表与当前规则数量不一致，请刷新后重试")
	}
	seen := make(map[string]bool, len(ruleIDs))
	for _, rawID := range ruleIDs {
		id := strings.TrimSpace(rawID)
		if !existing[id] || seen[id] {
			return errors.New("规则排序列表包含未知或重复的规则 ID，请刷新后重试")
		}
		seen[id] = true
	}
	for index, rawID := range ruleIDs {
		id := strings.TrimSpace(rawID)
		priority := (index + 1) * 10
		if _, err := tx.ExecContext(ctx, `UPDATE policy_v2_routing_rules SET priority = ?, revision = revision + 1, updated_at = ? WHERE id = ?`, priority, unixTime(now), id); err != nil {
			return fmt.Errorf("update rule priority for %s: %w", id, err)
		}
	}
	return nil
}

func (r *PolicyRepository) SaveRoutingRuleMemberResolutions(ctx context.Context, resolutions []accesscontrol.MemberResolution) error {
	if len(resolutions) == 0 {
		return nil
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveRoutingRuleMemberResolutionsTx(ctx, tx, resolutions); err != nil {
		return err
	}
	return tx.Commit()
}

func saveRoutingRuleMemberResolutionsTx(ctx context.Context, tx *sql.Tx, resolutions []accesscontrol.MemberResolution) error {
	for _, raw := range resolutions {
		resolution, err := accesscontrol.NormalizeMemberResolution(raw)
		if err != nil {
			return err
		}
		lastIPv4, _ := json.Marshal(nonNilStrings(resolution.IPv4))
		lastIPv6, _ := json.Marshal(nonNilStrings(resolution.IPv6))
		if _, err := tx.ExecContext(ctx, `UPDATE policy_v2_routing_rule_members
			SET last_ipv4_json = ?, last_ipv6_json = ?
			WHERE rule_id = ? AND terminal_id = ? AND binding = ? AND upper(trim(anchor_mac)) = ?`,
			string(lastIPv4), string(lastIPv6), resolution.RuleID, resolution.TerminalID, accesscontrol.BindingAuto, resolution.AnchorMAC); err != nil {
			return fmt.Errorf("save unified member resolution for %s/%s: %w", resolution.RuleID, resolution.TerminalID, err)
		}
	}
	return nil
}

func (r *PolicyRepository) DeleteRoutingRule(ctx context.Context, id string, revision int64) error {
	if err := r.EnsureRoutingRulesMigrated(ctx); err != nil {
		return err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var currentRevision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM policy_v2_routing_rules WHERE id = ?`, id).Scan(&currentRevision); errors.Is(err, sql.ErrNoRows) {
		return policyv2.ErrRoutingRuleNotFound
	} else if err != nil {
		return err
	}
	if revision != currentRevision {
		return policyv2.ErrRevisionStale
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM policy_v2_routing_rules WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete routing rule: %w", err)
	}
	if err := bumpDesiredRevision(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *PolicyRepository) listRoutingRuleTargets(ctx context.Context, ruleID string) ([]string, error) {
	rows, err := r.store.db.QueryContext(ctx, `SELECT target_id FROM policy_v2_routing_rule_targets WHERE rule_id = ? ORDER BY position, target_id`, ruleID)
	if err != nil {
		return nil, fmt.Errorf("list routing rule targets: %w", err)
	}
	defer rows.Close()
	result := make([]string, 0)
	for rows.Next() {
		var targetID string
		if err := rows.Scan(&targetID); err != nil {
			return nil, err
		}
		result = append(result, targetID)
	}
	return result, rows.Err()
}

func (r *PolicyRepository) listRoutingRuleMembers(ctx context.Context, ruleID string) ([]policyv2.SubjectMember, error) {
	rows, err := r.store.db.QueryContext(ctx, `SELECT terminal_id, binding, anchor_mac, pinned_ipv4_json, pinned_ipv6_json, last_ipv4_json, last_ipv6_json FROM policy_v2_routing_rule_members WHERE rule_id = ? ORDER BY terminal_id`, ruleID)
	if err != nil {
		return nil, fmt.Errorf("list routing rule members: %w", err)
	}
	defer rows.Close()
	result := make([]policyv2.SubjectMember, 0)
	for rows.Next() {
		var member policyv2.SubjectMember
		var pinnedIPv4, pinnedIPv6, lastIPv4, lastIPv6 string
		if err := rows.Scan(&member.TerminalID, &member.Binding, &member.AnchorMAC, &pinnedIPv4, &pinnedIPv6, &lastIPv4, &lastIPv6); err != nil {
			return nil, err
		}
		member.PinnedIPv4 = decodeStringSlice(pinnedIPv4)
		member.PinnedIPv6 = decodeStringSlice(pinnedIPv6)
		member.LastIPv4 = decodeStringSlice(lastIPv4)
		member.LastIPv6 = decodeStringSlice(lastIPv6)
		result = append(result, member)
	}
	return result, rows.Err()
}

func (r *PolicyRepository) listRoutingRulePrefixes(ctx context.Context, ruleID string) ([]string, error) {
	rows, err := r.store.db.QueryContext(ctx, `SELECT prefix FROM policy_v2_routing_rule_prefixes WHERE rule_id = ? ORDER BY position, prefix`, ruleID)
	if err != nil {
		return nil, fmt.Errorf("list routing rule prefixes: %w", err)
	}
	defer rows.Close()
	result := make([]string, 0)
	for rows.Next() {
		var prefix string
		if err := rows.Scan(&prefix); err != nil {
			return nil, err
		}
		result = append(result, prefix)
	}
	return result, rows.Err()
}

// loadRoutingRuleSourceStateTx reads only the source-bearing portion needed to
// enforce canonical-write authority inside a proposal's SQLite transaction.
// The revision check and this read therefore share the same snapshot.
func loadRoutingRuleSourceStateTx(ctx context.Context, tx *sql.Tx, ruleID string) (*policyv2.RoutingRule, error) {
	if strings.TrimSpace(ruleID) == "" {
		return nil, nil
	}
	var rule policyv2.RoutingRule
	var enabled, includeKeywordDomains int
	var egressID, sourceScopeJSON sql.NullString
	var ingressLists, ingressInterfaces, internetInterfacesJSON, scheduleJSON string
	var createdAt, updatedAt int64
	err := tx.QueryRowContext(ctx, `SELECT id, name, action, egress_id, subject_mode, source_scope_json, ingress_interface_lists_json, ingress_interfaces_json, target_scope, internet_interfaces_json, schedule_json, priority, enabled, include_keyword_domains, revision, created_at, updated_at FROM policy_v2_routing_rules WHERE id = ?`, ruleID).Scan(&rule.ID, &rule.Name, &rule.Action, &egressID, &rule.Subject.Mode, &sourceScopeJSON, &ingressLists, &ingressInterfaces, &rule.TargetScope, &internetInterfacesJSON, &scheduleJSON, &rule.Priority, &enabled, &includeKeywordDomains, &rule.Revision, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rule.Action = rule.EffectiveAction()
	rule.TargetScope = rule.EffectiveTargetScope()
	rule.InternetInterfaces = decodeStringSlice(internetInterfacesJSON)
	rule.EgressID = egressID.String
	rule.Schedule = decodeRuleSchedule(scheduleJSON)
	rule.Enabled = enabled != 0
	rule.IncludeKeywordDomains = includeKeywordDomains != 0
	rule.SourceScope, err = decodeRoutingSourceScope(sourceScopeJSON)
	if err != nil {
		return nil, err
	}
	rule.Ingress = decodeTrafficIngressScope(ingressLists, ingressInterfaces)
	rule.CreatedAt, rule.UpdatedAt = timeFromUnix(createdAt), timeFromUnix(updatedAt)
	rule.Subject.Members, err = listRoutingRuleMembersTx(ctx, tx, ruleID)
	if err != nil {
		return nil, err
	}
	rule.Subject.Prefixes, err = listRoutingRulePrefixesTx(ctx, tx, ruleID)
	if err != nil {
		return nil, err
	}
	return &rule, nil
}

func listRoutingRuleMembersTx(ctx context.Context, tx *sql.Tx, ruleID string) ([]policyv2.SubjectMember, error) {
	rows, err := tx.QueryContext(ctx, `SELECT terminal_id, binding, anchor_mac, pinned_ipv4_json, pinned_ipv6_json, last_ipv4_json, last_ipv6_json FROM policy_v2_routing_rule_members WHERE rule_id = ? ORDER BY terminal_id`, ruleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]policyv2.SubjectMember, 0)
	for rows.Next() {
		var member policyv2.SubjectMember
		var pinnedIPv4, pinnedIPv6, lastIPv4, lastIPv6 string
		if err := rows.Scan(&member.TerminalID, &member.Binding, &member.AnchorMAC, &pinnedIPv4, &pinnedIPv6, &lastIPv4, &lastIPv6); err != nil {
			return nil, err
		}
		member.PinnedIPv4 = decodeStringSlice(pinnedIPv4)
		member.PinnedIPv6 = decodeStringSlice(pinnedIPv6)
		member.LastIPv4 = decodeStringSlice(lastIPv4)
		member.LastIPv6 = decodeStringSlice(lastIPv6)
		result = append(result, member)
	}
	return result, rows.Err()
}

func listRoutingRulePrefixesTx(ctx context.Context, tx *sql.Tx, ruleID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT prefix FROM policy_v2_routing_rule_prefixes WHERE rule_id = ? ORDER BY position, prefix`, ruleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]string, 0)
	for rows.Next() {
		var prefix string
		if err := rows.Scan(&prefix); err != nil {
			return nil, err
		}
		result = append(result, prefix)
	}
	return result, rows.Err()
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func decodeStringSlice(value string) []string {
	result := []string{}
	if strings.TrimSpace(value) == "" {
		return result
	}
	if err := json.Unmarshal([]byte(value), &result); err != nil || result == nil {
		return []string{}
	}
	sort.Strings(result)
	return result
}

func marshalRoutingSourceScope(scope *policyv2.RoutingSourceScope) (any, error) {
	if scope == nil {
		return nil, nil
	}
	normalized, err := policyv2.NormalizeRoutingSourceScope(scope)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("marshal routing rule source scope: %w", err)
	}
	return string(payload), nil
}

func decodeRoutingSourceScope(value sql.NullString) (*policyv2.RoutingSourceScope, error) {
	if !value.Valid || strings.TrimSpace(value.String) == "" {
		return nil, nil
	}
	var scope policyv2.RoutingSourceScope
	if err := json.Unmarshal([]byte(value.String), &scope); err != nil {
		return nil, err
	}
	return policyv2.NormalizeRoutingSourceScope(&scope)
}

func decodeTrafficIngressScope(lists, interfaces string) policyv2.TrafficIngressScope {
	return policyv2.NormalizeTrafficIngressScopeUnvalidated(policyv2.TrafficIngressScope{
		InterfaceLists: decodeStringSlice(lists),
		Interfaces:     decodeStringSlice(interfaces),
	})
}

func nullableText(value string) any {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return value
}

func marshalRuleSchedule(schedule accesscontrol.AccessSchedule) (string, error) {
	normalized, err := accesscontrol.NormalizeSchedule(schedule)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("marshal rule schedule: %w", err)
	}
	return string(payload), nil
}

func decodeRuleSchedule(raw string) accesscontrol.AccessSchedule {
	if strings.TrimSpace(raw) == "" {
		return accesscontrol.AlwaysSchedule()
	}
	var schedule accesscontrol.AccessSchedule
	if err := json.Unmarshal([]byte(raw), &schedule); err != nil {
		return accesscontrol.AlwaysSchedule()
	}
	normalized, err := accesscontrol.NormalizeSchedule(schedule)
	if err != nil {
		return accesscontrol.AlwaysSchedule()
	}
	return normalized
}
