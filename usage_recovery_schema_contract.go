package main

import "strings"

// The SQLite v1 layout shipped in all supported releases. The policy column is additive; the early activity-upgrade layout is explicitly
// recognized without the singleton CHECK or a next_sequence default.
const retentionScheduleTable = "usage_retention_schedule"
const retentionScheduleColumns = "id INTEGER PRIMARY KEY CHECK(id=1), completed_utc_day TEXT NOT NULL"
const releasedStateColumns = "id INTEGER PRIMARY KEY CHECK(id=1), storage_schema_version INTEGER NOT NULL, next_sequence INTEGER NOT NULL DEFAULT 0, last_prune_day TEXT, prices_json BLOB, preferences_json BLOB"
const oldActivityStateColumns = "id INTEGER PRIMARY KEY, storage_schema_version INTEGER NOT NULL, next_sequence INTEGER NOT NULL, last_prune_day TEXT, prices_json BLOB, preferences_json BLOB"
const recoveryPolicyColumnDDL = ", retention_policy_version INTEGER NOT NULL DEFAULT 0"

var releasedRecoveryTableColumns = map[string]string{
	retentionScheduleTable:  retentionScheduleColumns,
	"requests":              "sequence INTEGER PRIMARY KEY, requested_at_ns INTEGER NOT NULL, payload BLOB NOT NULL",
	"minute_aggregates":     "key BLOB PRIMARY KEY, minute_ns INTEGER NOT NULL, payload BLOB NOT NULL",
	"route_activity_owners": "id TEXT PRIMARY KEY, heartbeat_ns INTEGER NOT NULL",
	"route_activity":        "id TEXT PRIMARY KEY, owner_id TEXT NOT NULL, start_ns INTEGER NOT NULL, finish_ns INTEGER, route TEXT NOT NULL, stream INTEGER NOT NULL, outcome TEXT NOT NULL DEFAULT ''",
	"route_activity_events": "operation_id TEXT NOT NULL REFERENCES route_activity(id) ON DELETE CASCADE, ordinal INTEGER NOT NULL, payload BLOB NOT NULL, PRIMARY KEY(operation_id, ordinal)",
	"route_activity_usage":  "operation_id TEXT NOT NULL REFERENCES route_activity(id) ON DELETE CASCADE, attempt INTEGER NOT NULL, sequence INTEGER NOT NULL REFERENCES requests(sequence) ON DELETE CASCADE, PRIMARY KEY(operation_id, sequence)",
}

type recoveryTableLayout struct {
	oldState, policy bool
}

var recoveryDDLPunctuation = strings.NewReplacer("(", " ( ", ")", " ) ", ",", " , ", "=", " = ")

// Match complete known token sequences, not substrings of DDL or
// normalization that drops clauses. Only ASCII case and spacing, the
// optional CREATE guard, and quoting the already known table name vary.
func normalizeRecoveryCreate(table, raw string) string {
	for i := range len(raw) {
		if raw[i] == 0 || raw[i] >= 0x7f {
			return ""
		}
	}
	s := strings.TrimSuffix(strings.TrimSpace(raw), ";")
	s = strings.Join(strings.Fields(strings.ToLower(recoveryDDLPunctuation.Replace(s))), " ")
	if rest, ok := strings.CutPrefix(s, "create table if not exists "); ok {
		s = "create table " + rest
	}
	if rest, ok := strings.CutPrefix(s, "create table \""+table+"\" "); ok {
		s = "create table " + table + " " + rest
	}
	return s
}

func supportedRecoveryCreate(table, sql string) (recoveryTableLayout, bool) {
	got := normalizeRecoveryCreate(table, sql)
	matches := func(columns string) bool {
		return got == normalizeRecoveryCreate(table, "CREATE TABLE "+table+" ("+columns+")")
	}
	if table != "store_state" {
		columns, known := releasedRecoveryTableColumns[table]
		return recoveryTableLayout{}, known && matches(columns)
	}
	if matches(oldActivityStateColumns) {
		return recoveryTableLayout{oldState: true}, true
	}
	for _, layout := range []recoveryTableLayout{{}, {policy: true}} {
		columns := releasedStateColumns
		if layout.policy {
			columns += recoveryPolicyColumnDDL
		}
		if matches(columns) {
			return layout, true
		}
	}
	return recoveryTableLayout{}, false
}
