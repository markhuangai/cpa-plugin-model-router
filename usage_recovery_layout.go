package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// SQLite compares values using affinity. Keep both the storage class and
// original bytes for settings; an absent setting, empty text and empty blob
// are not interchangeable in the original store.
type recoveryValue struct {
	Kind string
	Data []byte
}

func recoveryValueOf(x any) (recoveryValue, bool) {
	switch v := x.(type) {
	case nil:
		return recoveryValue{Kind: "null"}, true
	case string:
		return recoveryValue{Kind: "text", Data: []byte(v)}, true
	case []byte:
		return recoveryValue{Kind: "blob", Data: append([]byte{}, v...)}, true
	}
	return recoveryValue{}, false
}
func (v recoveryValue) value() any {
	switch v.Kind {
	case "text":
		return string(v.Data)
	case "blob":
		if len(v.Data) == 0 {
			return []byte{}
		}
		return v.Data
	}
	return nil
}

type recoveryState struct {
	Sequence                   int64
	Policy                     int
	Prune, Prices, Preferences recoveryValue
	Revision                   uint64
}

func (s recoveryState) digest() string {
	fields := []any{s.Sequence, s.Prune, s.Prices, s.Preferences, s.Revision}
	data, _ := json.Marshal(fields)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

type recoverySchema map[string]bool

var usageIndexes = map[string]string{
	"requests_requested_at_sequence": "requests(requested_at_ns,sequence)",
	"minute_aggregates_minute":       "minute_aggregates(minute_ns)",
	"route_activity_start":           "route_activity(start_ns DESC,id DESC)",
	"route_activity_live":            "route_activity(owner_id) WHERE finish_ns IS NULL",
	"route_activity_usage_sequence":  "route_activity_usage(sequence)",
}

// Match the released definitions once. A foreign key check alone cannot detect
// an unexpected cascade that would delete settings during retention.
func readUsageSchema(tx *sql.Tx) (recoverySchema, error) {
	rows, err := tx.Query("SELECT type,name,sql FROM main.sqlite_schema WHERE sql IS NOT NULL")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	s := recoverySchema{}
	for rows.Next() {
		var kind, name, ddl string
		if err = rows.Scan(&kind, &name, &ddl); err != nil {
			return nil, err
		}
		switch kind {
		case "table":
			if name == "sqlite_stat1" || name == "sqlite_stat4" {
				continue
			}
			layout, ok := supportedRecoveryCreate(name, ddl)
			if !ok {
				return nil, invalidRecoveryState("unrecognized table definition")
			}
			s[name] = true
			if name == "store_state" {
				s["policy"] = layout.policy
				s["released_state_before_policy"] = !layout.policy && !layout.oldState
			}
		case "index":
			target, known := usageIndexes[name]
			if !known || normalizeRecoveryCreate("", ddl) != normalizeRecoveryCreate("", "CREATE INDEX "+name+" ON "+target) {
				return nil, invalidRecoveryState("unrecognized index definition")
			}
			s["index:"+name] = true
		default:
			return nil, invalidRecoveryState("schema object")
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if !s["store_state"] || !s["requests"] || !s["index:requests_requested_at_sequence"] {
		return nil, invalidRecoveryState("incomplete usage schema")
	}
	// Released SQLite stores require both objects. Current stores may predate their retirement.
	if s["minute_aggregates"] != s["index:minute_aggregates_minute"] || !s["policy"] && !s["minute_aggregates"] {
		return nil, invalidRecoveryState("incomplete legacy minute schema")
	}
	activity := 0
	for _, name := range []string{"route_activity_owners", "route_activity", "route_activity_events", "route_activity_usage"} {
		if s[name] {
			activity++
		}
	}
	if activity == 0 && s["released_state_before_policy"] && !s[retentionScheduleTable] {
		return s, nil
	}
	if activity != 4 || !s["index:route_activity_start"] || !s["index:route_activity_live"] || (s["policy"] || s[retentionScheduleTable]) && !s["index:route_activity_usage_sequence"] {
		return nil, invalidRecoveryState("incomplete activity schema")
	}
	// A prior build may have written this table. Only last_prune_day is updated now.
	if s[retentionScheduleTable] {
		var day string
		if err := tx.QueryRow("SELECT completed_utc_day FROM usage_retention_schedule WHERE id=1").Scan(&day); err != nil {
			return nil, errors.Join(err, invalidRecoveryState("missing scheduled day"))
		}
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			return nil, invalidRecoveryState("invalid scheduled day")
		}
	}
	return s, nil
}

func readRecoveryLayout(tx *sql.Tx) (recoverySchema, recoveryState, error) {
	s, err := readUsageSchema(tx)
	if err != nil {
		return nil, recoveryState{}, err
	}
	return readUsageState(tx, s)
}

func readUsageState(tx *sql.Tx, s recoverySchema) (recoverySchema, recoveryState, error) {
	var state recoveryState
	policy := "0"
	if s["policy"] {
		policy = "retention_policy_version"
	}
	var rows *sql.Rows
	var err error
	rows, err = tx.Query("SELECT id,storage_schema_version,next_sequence,last_prune_day,prices_json,preferences_json," + policy + " FROM store_state NOT INDEXED")
	if err != nil {
		return nil, state, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err = rows.Err(); err != nil {
			return nil, state, err
		}
		return nil, state, invalidRecoveryState("missing singleton")
	}
	var id, version, sequence, prune, price, prefs, p any
	if err = rows.Scan(&id, &version, &sequence, &prune, &price, &prefs, &p); err != nil {
		return nil, state, err
	}
	if rows.Next() {
		return nil, state, invalidRecoveryState("multiple singletons")
	}
	if err = rows.Err(); err != nil {
		return nil, state, err
	}
	seq, ok := sequence.(int64)
	pv, valid := p.(int64)
	if id != int64(1) || version != int64(usageStorageSchemaVersion) || !ok || seq < 0 || !valid || pv < 0 || pv > recoveryPolicyVersion {
		return nil, state, invalidRecoveryState("schema, sequence or policy version")
	}
	state.Sequence = seq
	state.Policy = int(pv)
	if state.Prune, ok = recoveryValueOf(prune); !ok || (state.Prune.Kind != "text" && state.Prune.Kind != "null") {
		return nil, state, invalidRecoveryState("prune marker")
	}
	if len(state.Prune.Data) > 0 {
		if _, err = time.Parse("2006-01-02", string(state.Prune.Data)); err != nil {
			return nil, state, invalidRecoveryState("prune date")
		}
	}
	if state.Prices, ok = recoveryValueOf(price); !ok {
		return nil, state, invalidRecoveryState("prices")
	}
	if state.Preferences, ok = recoveryValueOf(prefs); !ok {
		return nil, state, invalidRecoveryState("preferences")
	}
	if len(state.Prices.Data) != 0 {
		var b modelPriceBook
		if !decodeRecoveryPriceBook(state.Prices.Data, &b) {
			return nil, state, invalidRecoveryState("price format")
		}
		settings, err := normalizePriceSyncSettings(b.SyncSettings)
		if err != nil {
			return nil, state, invalidRecoveryState("price sync")
		}
		canonical, err := normalizeModelPrices(b.Prices, time.Unix(0, 0).UTC())
		if err != nil || !sameRecoveryBillingSelectors(b.Prices, canonical, settings) {
			return nil, state, invalidRecoveryState("price entries")
		}
		state.Revision = b.Revision
	}
	if len(state.Preferences.Data) != 0 {
		var pref storedDashboardPreferences
		if !decodeRecoveryPreferences(state.Preferences.Data, &pref) {
			return nil, state, invalidRecoveryState("preference format")
		}
	}
	var largest any
	err = tx.QueryRow("SELECT sequence FROM requests NOT INDEXED ORDER BY rowid DESC LIMIT 1").Scan(&largest)
	if err == nil {
		if n, valid := largest.(int64); !valid || n > state.Sequence {
			return nil, state, invalidRecoveryState("maximum request sequence")
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, state, err
	}
	return s, state, nil
}

// Released writers save normalized preferences, with the grouping version
// absent before v0.5.8. Verify only present values without using live
// defaults to certify a null, mistyped or unrecognized persisted scalar.
func decodeRecoveryPreferences(raw []byte, pref *storedDashboardPreferences) bool {
	members, ok := recoveryJSONMembers(raw)
	if !ok {
		return false
	}
	for name, value := range members {
		if !lowerASCIIMemberName(name) {
			return false
		}
		switch name {
		case "hidden_request_columns", "hidden_group_columns", "hidden_token_series":
			// A nil list is representable by released writers.
		default:
			if !nonNullRecoveryMember(value) {
				return false
			}
		}
	}
	if !decodeRecoverySettings(raw, pref) || pref.GroupingVersion < 0 || pref.GroupingVersion > currentGroupingVersion {
		return false
	}
	// Released saves normalize a user-input zero to the default before
	// persisting it. A stored size must be in range if it actually exists.
	for _, field := range [...]struct {
		name string
		size int
	}{
		{"request_page_size", pref.RequestPageSize},
		{"group_page_size", pref.GroupPageSize},
	} {
		if _, present := members[field.name]; present && (field.size < 1 || field.size > maxDashboardPageSize) {
			return false
		}
	}
	normalized, err := normalizeDashboardPreferences(pref.dashboardPreferences)
	if err != nil {
		return false
	}
	// The dashboard uses exact set membership, not the trim used on
	// settings input. The normalizer already checked supported values.
	// Order and duplicates do not alter visibility; nil stays nil.
	for _, list := range [][]string{pref.HiddenRequestColumns, pref.HiddenGroupColumns, pref.HiddenTokenSeries} {
		for _, selector := range list {
			if selector != strings.TrimSpace(selector) {
				return false
			}
		}
	}
	// The same enum sets apply across released preferences. On a live
	// settings write the normalizer may choose a fallback. In stored
	// settings a present enum must already be a known nonempty value.
	for _, field := range [...]struct{ name, stored, canonical string }{
		{"time_range", pref.TimeRange, normalized.TimeRange},
		{"granularity", pref.Granularity, normalized.Granularity},
		{"request_sort", pref.RequestSort, normalized.RequestSort},
		{"request_order", pref.RequestOrder, normalized.RequestOrder},
		{"group_dimension", pref.GroupDimension, normalized.GroupDimension},
		{"group_sort", pref.GroupSort, normalized.GroupSort},
		{"group_order", pref.GroupOrder, normalized.GroupOrder},
	} {
		if _, present := members[field.name]; present && field.stored != field.canonical {
			return false
		}
	}
	return true
}

// A newer setting that the installed codecs cannot interpret is critical,
// unlike optional extra fields in retained request payloads.
func decodeRecoverySettings(raw []byte, target any) bool {
	if !recoveryObject(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(target) == nil
}

func recoveryObject(raw []byte) bool {
	b := bytes.TrimSpace(raw)
	return len(b) > 1 && b[0] == '{' && json.Valid(b)
}
func (s recoveryState) write(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE store_state SET next_sequence=?,last_prune_day=?,prices_json=?,preferences_json=?,retention_policy_version=? WHERE id=1", s.Sequence, s.Prune.value(), s.Prices.value(), s.Preferences.value(), recoveryPolicyVersion); err != nil {
		return err
	}
	return tx.Commit()
}
