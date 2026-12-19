package main

import (
	"bytes"
	"context"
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
	ScheduledDay               string
}

func (s recoveryState) digest() string {
	fields := []any{s.Sequence, s.Prune, s.Prices, s.Preferences, s.Revision}
	// Earlier private journals used exactly the original five-field digest.
	// An absent optional scheduler marker retains that durable encoding.
	if s.ScheduledDay != "" {
		fields = append(fields, s.ScheduledDay)
	}
	data, _ := json.Marshal(fields)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

type recoverySchema map[string]bool
type recoveryColumn struct {
	name, typ   string
	pk, notNull int
	defaultSQL  string
}

// Column metadata is checked as well as CREATE text: SQLite reports the
// actual ordered columns, nullability, defaults and primary-key ordinals.
// Retain SQLite's historical nullable TEXT/BLOB primary-key declarations.
var recoveryColumns = map[string][]recoveryColumn{
	"store_state": {
		{"id", "INTEGER", 1, 0, ""}, {"storage_schema_version", "INTEGER", 0, 1, ""},
		{"next_sequence", "INTEGER", 0, 1, "0"}, {"last_prune_day", "TEXT", 0, 0, ""},
		{"prices_json", "BLOB", 0, 0, ""}, {"preferences_json", "BLOB", 0, 0, ""},
		{"retention_policy_version", "INTEGER", 0, 1, "0"},
	},
	retentionScheduleTable:  {{"id", "INTEGER", 1, 0, ""}, {"completed_utc_day", "TEXT", 0, 1, ""}},
	"requests":              {{"sequence", "INTEGER", 1, 0, ""}, {"requested_at_ns", "INTEGER", 0, 1, ""}, {"payload", "BLOB", 0, 1, ""}},
	"minute_aggregates":     {{"key", "BLOB", 1, 0, ""}, {"minute_ns", "INTEGER", 0, 1, ""}, {"payload", "BLOB", 0, 1, ""}},
	"route_activity_owners": {{"id", "TEXT", 1, 0, ""}, {"heartbeat_ns", "INTEGER", 0, 1, ""}},
	"route_activity":        {{"id", "TEXT", 1, 0, ""}, {"owner_id", "TEXT", 0, 1, ""}, {"start_ns", "INTEGER", 0, 1, ""}, {"finish_ns", "INTEGER", 0, 0, ""}, {"route", "TEXT", 0, 1, ""}, {"stream", "INTEGER", 0, 1, ""}, {"outcome", "TEXT", 0, 1, "''"}},
	"route_activity_events": {{"operation_id", "TEXT", 1, 1, ""}, {"ordinal", "INTEGER", 2, 1, ""}, {"payload", "BLOB", 0, 1, ""}},
	"route_activity_usage":  {{"operation_id", "TEXT", 1, 1, ""}, {"attempt", "INTEGER", 0, 1, ""}, {"sequence", "INTEGER", 2, 1, ""}},
}

func recoveryColumnsFor(table string, layout recoveryTableLayout) []recoveryColumn {
	columns := recoveryColumns[table]
	if table != "store_state" {
		return columns
	}
	expected := make([]recoveryColumn, 0, len(columns))
	for _, col := range columns {
		switch col.name {
		case "retention_policy_version":
			if !layout.policy {
				continue
			}
		case "next_sequence":
			if layout.oldState {
				col.defaultSQL = ""
			}
		}
		expected = append(expected, col)
	}
	return expected
}

type recoveryIndexColumn struct {
	name       string
	descending bool
}
type recoveryIndex struct {
	name, table, predicate string
	columns                []recoveryIndexColumn
	primaryKey             bool
}

var recoveryIndexes = []recoveryIndex{
	{"requests_requested_at_sequence", "requests", "", []recoveryIndexColumn{{"requested_at_ns", false}, {"sequence", false}}, false},
	{"minute_aggregates_minute", "minute_aggregates", "", []recoveryIndexColumn{{"minute_ns", false}}, false},
	{"route_activity_start", "route_activity", "", []recoveryIndexColumn{{"start_ns", true}, {"id", true}}, false},
	{"route_activity_live", "route_activity", "where finish_ns is null", []recoveryIndexColumn{{"owner_id", false}}, false},
	{"route_activity_usage_sequence", "route_activity_usage", "", []recoveryIndexColumn{{"sequence", false}}, false},
}

// SQLite synthesizes these exact non-rowid primary-key indexes. No
// additional implicit UNIQUE index belongs to a supported historical layout.
var recoveryPrimaryIndexes = []recoveryIndex{
	{"sqlite_autoindex_minute_aggregates_1", "minute_aggregates", "", []recoveryIndexColumn{{"key", false}}, true},
	{"sqlite_autoindex_route_activity_owners_1", "route_activity_owners", "", []recoveryIndexColumn{{"id", false}}, true},
	{"sqlite_autoindex_route_activity_1", "route_activity", "", []recoveryIndexColumn{{"id", false}}, true},
	{"sqlite_autoindex_route_activity_events_1", "route_activity_events", "", []recoveryIndexColumn{{"operation_id", false}, {"ordinal", false}}, true},
	{"sqlite_autoindex_route_activity_usage_1", "route_activity_usage", "", []recoveryIndexColumn{{"operation_id", false}, {"sequence", false}}, true},
}

func recoveryIndexMatches(tx *sql.Tx, want recoveryIndex, owner string, statement sql.NullString) (bool, error) {
	if owner != want.table || statement.Valid == want.primaryKey {
		return false, nil
	}
	// index_list anchors the probe to the table and confirms the index is
	// ordinary, explicitly created, nonunique, and not partially populated
	// unless the contract explicitly expects a predicate.
	rows, err := tx.Query("PRAGMA main.index_list(" + want.table + ")")
	if err != nil {
		return false, err
	}
	found, shape := false, false
	for rows.Next() {
		var sequence, unique, partial int
		var name, origin string
		if err = rows.Scan(&sequence, &name, &unique, &origin, &partial); err != nil {
			break
		}
		if name == want.name {
			found = true
			if want.primaryKey {
				shape = unique == 1 && origin == "pk" && partial == 0
			} else {
				shape = unique == 0 && origin == "c" && (partial == 0 && want.predicate == "" || partial == 1 && want.predicate != "")
			}
		}
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	if !found || !shape {
		return false, nil
	}
	if want.predicate != "" {
		normalized := strings.Join(strings.Fields(strings.ToLower(statement.String)), " ")
		i := strings.Index(normalized, " where ")
		if i < 0 || normalized[i+1:] != want.predicate {
			return false, nil
		}
	}
	// Unlike index_info, index_xinfo checks key and auxiliary columns,
	// collation, ordering, and expression-versus-column identity.
	rows, err = tx.Query("PRAGMA main.index_xinfo(" + want.name + ")")
	if err != nil {
		return false, err
	}
	n, aux := 0, 0
	correct := true
	for rows.Next() {
		var sequence, cid, descending, key int
		var name, collation sql.NullString
		if err = rows.Scan(&sequence, &cid, &name, &descending, &collation, &key); err != nil {
			break
		}
		if key == 0 {
			// Rowid tables have one auxiliary locator, not another user key.
			if aux != 0 || sequence != len(want.columns) || cid != -1 || name.Valid || descending != 0 || !collation.Valid || !strings.EqualFold(collation.String, "BINARY") {
				correct = false
			}
			aux++
			continue
		}
		if key != 1 || n >= len(want.columns) || sequence != n || cid < 0 || !name.Valid || name.String != want.columns[n].name || descending < 0 || descending > 1 || (descending == 1) != want.columns[n].descending || !collation.Valid || !strings.EqualFold(collation.String, "BINARY") {
			correct = false
		}
		n++
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	return correct && n == len(want.columns) && aux == 1, nil
}

func readRecoveryLayout(tx *sql.Tx) (recoverySchema, recoveryState, error) {
	return readRecoverySourceLayout(tx, false)
}

// Only a digest-bound authorized source being copied may lack a recognized
// derived index after a scheduled pass. Ordinary and rebuilt layouts still
// require the complete schema, and format, PK and singleton checks never relax.
func readRecoverySourceLayout(tx *sql.Tx, authorizedCopy bool) (recoverySchema, recoveryState, error) {
	s := recoverySchema{}
	var state recoveryState
	type indexObject struct {
		owner     string
		statement sql.NullString
	}
	indexes := map[string]indexObject{}
	tableLayouts := map[string]recoveryTableLayout{}
	knownIndexes := map[string]recoveryIndex{}
	for _, specs := range [][]recoveryIndex{recoveryIndexes, recoveryPrimaryIndexes} {
		for _, spec := range specs {
			knownIndexes[spec.name] = spec
		}
	}
	rows, err := tx.Query("SELECT type,name,tbl_name,sql FROM main.sqlite_schema NOT INDEXED")
	if err != nil {
		return nil, state, err
	}
	for rows.Next() {
		var typ, name, parent string
		var statement sql.NullString
		if err = rows.Scan(&typ, &name, &parent, &statement); err != nil {
			break
		}
		// SQLite planner statistics are disposable and add no constraints.
		if typ == "table" && (name == "sqlite_stat1" || name == "sqlite_stat4") {
			continue
		}
		switch typ {
		case "table":
			layout, valid := supportedRecoveryCreate(name, statement.String)
			if !statement.Valid || !valid || parent != name || s[name] {
				err = invalidRecoveryState("unrecognized table definition")
				break
			}
			s[name] = true
			tableLayouts[name] = layout
		case "index":
			// An unfamiliar index on a supported table can still add a
			// constraint. Never discard it while rebuilding known indexes.
			spec, supported := knownIndexes[name]
			_, duplicate := indexes[name]
			if !supported || spec.table != parent || duplicate {
				err = invalidRecoveryState("unrecognized index definition")
				break
			}
			indexes[name] = indexObject{parent, statement}
		default:
			err = invalidRecoveryState("schema object")
		}
		if err != nil {
			break
		}
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return nil, state, err
	}
	if !s["requests"] || !s["store_state"] {
		return nil, state, invalidRecoveryState("required table")
	}
	for name, layout := range tableLayouts {
		expected := recoveryColumnsFor(name, layout)
		// Name has already been matched to a compile-time schema key.
		rows, err = tx.Query("PRAGMA main.table_xinfo(" + name + ")")
		if err != nil {
			return nil, state, err
		}
		ordinal := 0
		for rows.Next() {
			var cid, notNull, pk, hidden int
			var col, typ string
			var def sql.NullString
			if err = rows.Scan(&cid, &col, &typ, &notNull, &def, &pk, &hidden); err != nil {
				break
			}
			if ordinal >= len(expected) {
				err = invalidRecoveryState("unexpected column")
				break
			}
			want := expected[ordinal]
			if cid != ordinal || col != want.name || strings.ToUpper(typ) != want.typ || pk != want.pk || notNull != want.notNull || hidden != 0 ||
				def.Valid != (want.defaultSQL != "") || def.String != want.defaultSQL {
				err = invalidRecoveryState("unrecognized column metadata")
				break
			}
			ordinal++
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return nil, state, err
		}
		if ordinal != len(expected) {
			return nil, state, invalidRecoveryState("missing column")
		}
	}
	stateLayout := tableLayouts["store_state"]
	s["policy"] = stateLayout.policy
	s["released_state_before_policy"] = !stateLayout.policy && !stateLayout.oldState
	// Verify the complete relationship contract for every known table,
	// not just the two join tables. A foreign-key check can report zero
	// violations for a harmful satisfied CASCADE, which could later delete
	// the singleton and price book during ordinary request retention.
	expectedForeignKeys := map[string]map[string]string{
		"route_activity_events": {"operation_id": "route_activity.id"},
		"route_activity_usage":  {"operation_id": "route_activity.id", "sequence": "requests.sequence"},
	}
	for table := range recoveryColumns {
		if !s[table] {
			continue
		}
		want := expectedForeignKeys[table]
		rows, err = tx.Query("PRAGMA main.foreign_key_list(" + table + ")")
		if err != nil {
			return nil, state, err
		}
		seen := map[string]bool{}
		for rows.Next() {
			var id, seq int
			var parent, from, to, onUpdate, onDelete, match string
			if err = rows.Scan(&id, &seq, &parent, &from, &to, &onUpdate, &onDelete, &match); err != nil {
				break
			}
			if seq != 0 || want[from] != parent+"."+to || seen[from] || onUpdate != "NO ACTION" || onDelete != "CASCADE" || match != "NONE" {
				err = invalidRecoveryState("unrecognized foreign key definition")
				break
			}
			seen[from] = true
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return nil, state, err
		}
		if len(seen) != len(want) {
			return nil, state, invalidRecoveryState("missing foreign key")
		}
	}
	policy := "0"
	if stateLayout.policy {
		policy = "retention_policy_version"
	}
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
	// A readable maximum can disprove the critical high-water mark before
	// creating any marker. A damaged right edge is not proof of an invalid
	// high-water mark: the bounded walker checks every reachable identity.
	var largest any
	err = tx.QueryRow("SELECT sequence FROM requests NOT INDEXED ORDER BY rowid DESC LIMIT 1").Scan(&largest)
	if err == nil {
		if n, valid := largest.(int64); !valid || n > state.Sequence {
			return nil, state, invalidRecoveryState("maximum request sequence")
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !isSQLiteCorruption(err) {
		return nil, state, err
	}
	for name, want := range knownIndexes {
		obj, exists := indexes[name]
		if !exists {
			if want.primaryKey && s[want.table] {
				return nil, state, invalidRecoveryState("missing primary key index")
			}
			continue // Classify absent explicit indexes against the release shape below.
		}
		valid, e := recoveryIndexMatches(tx, want, obj.owner, obj.statement)
		if e != nil {
			return nil, state, e
		}
		if !valid {
			// A readable but different definition is not physical index
			// corruption. It may add uniqueness or a different filter and
			// cannot be silently replaced as if it were a known index.
			return nil, state, invalidRecoveryState("unrecognized index definition")
		}
		if !want.primaryKey {
			s["index:"+name] = true
		}
	}
	if s[retentionScheduleTable] {
		// DDL, column and relationship checks already ran above. Validate
		// the scheduler singleton independently from index presence so
		// an approved copy can retain that exact verified day.
		state.ScheduledDay, err = readRetentionScheduleDay(context.Background(), tx)
		if err != nil {
			return nil, state, err
		}
		if !completeRecoveryTables(s) || !authorizedCopy && len(missingRecoveryIndexes(s, recoveryPolicyVersion)) != 0 {
			return nil, state, invalidRecoveryState("scheduler metadata on incomplete schema")
		}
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

func currentRecoveryLayout(s recoverySchema) bool {
	return supportedRecoveryLayout(s)
}

func supportedRecoveryLayout(s recoverySchema) bool {
	return completeRecoveryTables(s) && len(missingRecoveryIndexes(s, recoveryPolicyVersion)) == 0 && s["policy"]
}

func completeRecoveryTables(s recoverySchema) bool {
	for table := range recoveryColumns {
		if table != retentionScheduleTable && !s[table] {
			return false
		}
	}
	return true
}

// A released pre-activity table layout deliberately has no route tables.
// Outside that represented shape, a known missing history table
// is not evidence that the table ever contained zero rows.
// Unknown schema shapes are still rejected by readRecoveryLayout first.
func missingRecoveryHistory(s recoverySchema) []string {
	if releasedBeforeActivity(s) {
		return nil
	}
	var missing []string
	for _, table := range [...]string{
		"minute_aggregates", "route_activity_owners", "route_activity", "route_activity_events", "route_activity_usage",
	} {
		if !s[table] {
			missing = append(missing, table)
		}
	}
	return missing
}

// The stock SQLite releases all wrote the two core indexes, plus start
// and live indexes alongside the activity table from v0.6.0 onward. The
// sequence lookup is later additive, expected once the policy is adopted
// or when a completed current scheduler pass proves it was already needed.
func missingRecoveryIndexes(s recoverySchema, policy int) []string {
	var missing []string
	for _, index := range recoveryIndexes {
		if index.name == "route_activity_usage_sequence" && policy < recoveryPolicyVersion && !s[retentionScheduleTable] {
			continue
		}
		if s[index.table] && !s["index:"+index.name] {
			missing = append(missing, index.name)
		}
	}
	return missing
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
	if s.ScheduledDay != "" {
		if err := recordRetentionScheduleDay(tx, s.ScheduledDay); err != nil {
			return err
		}
	}
	return tx.Commit()
}
