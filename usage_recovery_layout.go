package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
)

// Keep SQLite's nil, string and []byte values intact so copying settings preserves their storage classes.
type recoveryState struct {
	Sequence                   int64
	Policy                     int
	Prune, Prices, Preferences any
}

type usageQuery func(string, int, func([]any) error) error

func queryUsage(ctx context.Context, tx *sql.Tx) usageQuery {
	return func(query string, n int, visit func([]any) error) error {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		values, ptrs := make([]any, n), make([]any, n)
		for i := range values {
			ptrs[i] = &values[i]
		}
		for rows.Next() {
			if err = rows.Scan(ptrs...); err != nil {
				return err
			}
			if err = visit(values); err != nil {
				return err
			}
		}
		return rows.Err()
	}
}

func (q usageQuery) singleton(sql string, n int) ([]any, error) {
	var row []any
	err := q(sql, n, func(v []any) error {
		if row != nil {
			return invalidRecoveryState("multiple singletons")
		}
		row = append([]any(nil), v...)
		return nil
	})
	if err == nil && row == nil {
		err = invalidRecoveryState("missing singleton")
	}
	return row, err
}

// Both generations use schema version 1. Only the current writer stores a retention policy.
func (q usageQuery) legacyLayout() (bool, error) {
	v, err := q.singleton(`SELECT
		EXISTS(SELECT 1 FROM pragma_table_info('store_state') WHERE lower(name)='retention_policy_version'),
		(SELECT count(*) FROM pragma_table_info('store_state') WHERE lower(name) IN
			('id','storage_schema_version','next_sequence','last_prune_day','prices_json','preferences_json')),
		(SELECT count(*) FROM pragma_table_info('requests') WHERE lower(name) IN ('requested_at_ns','payload')),
		(SELECT count(*)=1 AND min(lower(name)='sequence' AND lower(type)='integer')
			FROM pragma_table_info('requests') WHERE pk>0)`, 4)
	if err != nil {
		return false, err
	}
	if v[1] != int64(6) || v[2] != int64(2) || v[3] != int64(1) {
		return false, invalidRecoveryState("required settings, request fields or sequence key")
	}
	return v[0] == int64(0), nil
}

func readCurrentState(tx *sql.Tx) (recoveryState, error) {
	q := queryUsage(context.Background(), tx)
	legacy, err := q.legacyLayout()
	if err != nil {
		return recoveryState{}, err
	}
	if legacy {
		return recoveryState{}, errLegacyImport
	}
	state, err := q.settings(legacy)
	if err != nil {
		return state, err
	}
	// Resolve the columns used by live activity without scanning historical rows.
	rows, err := tx.Query(`SELECT o.id,o.heartbeat_ns,a.id,a.owner_id,a.start_ns,a.finish_ns,a.route,a.stream,a.outcome,
		e.operation_id,e.ordinal,e.payload,u.operation_id,u.attempt,u.sequence
		FROM route_activity_owners o,route_activity a,route_activity_events e,route_activity_usage u LIMIT 0`)
	if err != nil {
		return state, errors.Join(errCriticalSQLiteState, err)
	}
	if err = rows.Close(); err != nil {
		return state, err
	}
	var largest any
	err = tx.QueryRow("SELECT sequence FROM requests NOT INDEXED ORDER BY sequence DESC LIMIT 1").Scan(&largest)
	if err == nil {
		if n, valid := largest.(int64); !valid || n > state.Sequence {
			return state, invalidRecoveryState("maximum request sequence")
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return state, err
	}
	return state, nil
}

func (q usageQuery) settings(legacy bool) (recoveryState, error) {
	var state recoveryState
	policy := "0"
	if !legacy {
		policy = "retention_policy_version"
	}
	v, err := q.singleton("SELECT id,storage_schema_version,next_sequence,last_prune_day,prices_json,preferences_json,"+policy+" FROM store_state NOT INDEXED", 7)
	if err != nil {
		return state, err
	}
	id, version, sequence, prune, price, prefs, p := v[0], v[1], v[2], v[3], v[4], v[5], v[6]
	seq, ok := sequence.(int64)
	pv, valid := p.(int64)
	if id != int64(1) || version != int64(usageStorageSchemaVersion) || !ok || seq < 0 || seq == math.MaxInt64 || !valid || pv < 0 || pv > recoveryPolicyVersion {
		return state, invalidRecoveryState("schema, sequence or policy version")
	}
	state = recoveryState{Sequence: seq, Policy: int(pv), Prune: prune, Prices: price, Preferences: prefs}
	day, ok := prune.(string)
	if !ok && prune != nil {
		return state, invalidRecoveryState("prune marker")
	}
	if day != "" {
		if _, err = time.Parse(time.DateOnly, day); err != nil {
			return state, invalidRecoveryState("prune date")
		}
	}
	prices, ok := rawRecoveryJSON(price)
	if !ok && price != nil {
		return state, invalidRecoveryState("prices")
	}
	if len(prices) > 0 {
		var b modelPriceBook
		if !decodeRecoveryPriceBook(prices, &b) {
			return state, invalidRecoveryState("price format")
		}
		settings, err := normalizePriceSyncSettings(b.SyncSettings)
		if err != nil {
			return state, invalidRecoveryState("price sync")
		}
		canonical, err := normalizeModelPrices(b.Prices, time.Unix(0, 0).UTC())
		if err != nil || !sameRecoveryBillingSelectors(b.Prices, canonical, settings) {
			return state, invalidRecoveryState("price entries")
		}
	}
	preferences, ok := rawRecoveryJSON(prefs)
	if !ok && prefs != nil {
		return state, invalidRecoveryState("preferences")
	}
	if len(preferences) > 0 {
		var pref storedDashboardPreferences
		if !decodeRecoveryPreferences(preferences, &pref) {
			return state, invalidRecoveryState("preference format")
		}
	}
	return state, nil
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
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(target) == nil
}

func (s recoveryState) write(db *sql.DB) error {
	_, err := db.Exec("UPDATE store_state SET next_sequence=?,last_prune_day=?,prices_json=?,preferences_json=?,retention_policy_version=? WHERE id=1", s.Sequence, s.Prune, s.Prices, s.Preferences, recoveryPolicyVersion)
	return err
}
