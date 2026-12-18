package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Table accumulators are independent of scan order: a damaged b-tree may
// yield its right half in descending order. Counts and sums of fully framed
// SHA-256 row digests cover complete logical keys and raw copied contents.
type recoveryDigest struct {
	Count uint64
	Sum   [32]byte
}

func recoveryRowHash(vals []any) ([]byte, error) {
	h := sha256.New()
	for _, v := range vals {
		switch x := v.(type) {
		case int64:
			var n [8]byte
			binary.BigEndian.PutUint64(n[:], uint64(x))
			writeDigestPair(h, []byte("int"), n[:])
		case float64:
			var n [8]byte
			binary.BigEndian.PutUint64(n[:], math.Float64bits(x))
			writeDigestPair(h, []byte("float"), n[:])
		case bool:
			if x {
				writeDigestPair(h, []byte("bool"), []byte{1})
			} else {
				writeDigestPair(h, []byte("bool"), []byte{0})
			}
		case time.Time:
			writeDigestPair(h, []byte("time"), []byte(x.Format(time.RFC3339Nano)))
		case string:
			writeDigestPair(h, []byte("text"), []byte(x))
		case []byte:
			writeDigestPair(h, []byte("blob"), x)
		case nil:
			writeDigestPair(h, []byte("null"), nil)
		default:
			return nil, invalidRecoveryState("unknown SQLite storage class")
		}
	}
	return h.Sum(nil), nil
}
func (d *recoveryDigest) add(vals []any) error {
	hash, err := recoveryRowHash(vals)
	if err != nil {
		return err
	}
	carry := 0
	for i := len(hash) - 1; i >= 0; i-- {
		n := int(d.Sum[i]) + int(hash[i]) + carry
		d.Sum[i] = byte(n)
		carry = n >> 8
	}
	d.Count++
	return nil
}

type recoveryTotals struct{ Counts, ByMinute [12]uint64 }

func (r *recoveryTotals) add(key []byte, c usageCounters, latency, ttft uint64) {
	a := [12]uint64{c.Requests, c.FailedRequests, c.InputTokens, c.OutputTokens, c.ReasoningTokens, c.CachedTokens, c.CacheReadTokens, c.EffectiveCacheReadTokens, c.CacheCreationTokens, c.TotalTokens, latency, ttft}
	h := sha256.Sum256(key)
	weight := binary.BigEndian.Uint64(h[:8]) | 1
	for i, v := range a {
		r.Counts[i] += v
		r.ByMinute[i] += v * weight
	}
}
func aggregateIdentity(a minuteAggregate) []byte {
	fields := []string{a.Attribution, a.RouterModel, a.ProviderModel, a.Provider, a.Source, a.ServiceTier, a.Result}
	if a.ProviderModelState != "" {
		fields = append(fields, a.ProviderModelState)
	}
	raw, _ := json.Marshal(fields)
	return append(timestampPrefix(a.Minute), raw...)
}
func requestIdentity(r storedUsageRecord) []byte {
	return aggregateIdentity(minuteAggregate{Minute: r.RequestedAt.UTC().Truncate(time.Minute), Attribution: r.Attribution, RouterModel: r.RouterModel, ProviderModel: r.ProviderModel, Provider: r.Provider, Source: r.Source, ServiceTier: r.ServiceTier, Result: r.result(), ProviderModelState: r.ProviderModelState})
}

type recoveryLoss struct {
	Invalid, Expired, Orphans, Duplicates map[string]uint64
	Unknown                               map[string]bool
	MissingIndexes                        []string `json:"missing_indexes,omitempty"`
}

func newRecoveryLoss() recoveryLoss {
	return recoveryLoss{
		Invalid: map[string]uint64{}, Expired: map[string]uint64{}, Orphans: map[string]uint64{},
		Duplicates: map[string]uint64{}, Unknown: map[string]bool{},
	}
}
func (l recoveryLoss) hasHistoryDamage() bool {
	return len(l.Invalid)+len(l.Orphans)+len(l.Duplicates)+len(l.Unknown) > 0
}
func (l recoveryLoss) hasDamage() bool {
	return l.hasHistoryDamage() || len(l.MissingIndexes) != 0
}

type recoveryExpected struct {
	State    string
	Sequence int64
	Revision uint64
	Tables   map[string]recoveryDigest
	Totals   recoveryTotals
}
type recoveryWalk struct {
	state                   recoveryState
	schema                  recoverySchema
	dst                     *sql.DB
	batch                   *sql.Tx
	count                   int
	cutoff                  int64
	op                      *recoverOp
	result                  recoveryExpected
	loss                    recoveryLoss
	allRequests, allMinutes recoveryTotals
	correctedRequests       uint64
}

func newRecoveryWalk(st recoveryState, s recoverySchema, dst *sql.DB, cutoff int64, op *recoverOp) *recoveryWalk {
	return &recoveryWalk{state: st, schema: s, dst: dst, cutoff: cutoff, op: op, loss: newRecoveryLoss(), result: recoveryExpected{State: st.digest(), Sequence: st.Sequence, Revision: st.Revision, Tables: map[string]recoveryDigest{}}}
}
func (w *recoveryWalk) consistentTotals() bool {
	return !w.schema["minute_aggregates"] && w.state.Policy == 0 || w.allRequests == w.allMinutes
}
func (w *recoveryWalk) commit() error {
	if w.batch == nil {
		return nil
	}
	tx := w.batch
	w.batch = nil
	w.count = 0
	err := tx.Commit()
	if err == nil {
		w.op.batchDone()
	}
	return err
}
func (w *recoveryWalk) begin() error {
	if w.batch != nil || w.dst == nil {
		return nil
	}
	var err error
	w.batch, err = w.dst.Begin()
	return err
}
func (w *recoveryWalk) run(tx *sql.Tx) error {
	return w.walkTables(context.Background(), tx, false)
}

func (w *recoveryWalk) walkTables(ctx context.Context, tx *sql.Tx, activityOnly bool) (ret error) {
	type spec struct {
		name, columns string
		handle        func([]any) error
	}
	if w.dst != nil {
		// The reverse and bounded probes can revisit the same exact bytes.
		// Use bounded memory, not an unbounded Go map of all source row IDs.
		// A different valid payload at the same torn rowid remains eligible,
		// and the real destination primary key de-duplicates logical identity.
		if _, err := w.dst.Exec("PRAGMA temp_store=FILE"); err != nil {
			return err
		}
		if _, err := w.dst.Exec("CREATE TEMP TABLE recovery_seen(rowid_value INTEGER NOT NULL, content BLOB NOT NULL, PRIMARY KEY(rowid_value,content)) WITHOUT ROWID"); err != nil {
			return err
		}
		// Record expiration from the already validated table walk. Parent
		// lookups against a torn source index cannot prove why a staged
		// parent is missing. Temp storage stays bounded in process memory.
		for _, stmt := range []string{
			"CREATE TEMP TABLE recovery_expired_requests(id INTEGER PRIMARY KEY)",
			"CREATE TEMP TABLE recovery_expired_operations(id TEXT PRIMARY KEY) WITHOUT ROWID",
		} {
			if _, err := w.dst.Exec(stmt); err != nil {
				return err
			}
		}
	}
	defer func() {
		if w.batch != nil {
			_ = w.batch.Rollback()
		}
	}()
	for _, t := range []spec{
		{"route_activity_owners", "id,heartbeat_ns", w.ownerLease},
		{"requests", "sequence,requested_at_ns,payload", w.request},
		{"route_activity", "id,owner_id,start_ns,finish_ns,route,stream,outcome", w.operation},
		{"route_activity_events", "operation_id,ordinal,payload", w.event},
		{"route_activity_usage", "operation_id,attempt,sequence", w.link},
		{"minute_aggregates", "key,minute_ns,payload", w.minute},
	} {
		if !w.schema[t.name] || activityOnly && (t.name == "requests" || t.name == "minute_aggregates") {
			continue
		}
		phase := "validate_history"
		if w.dst != nil {
			phase = "copy_history"
		}
		w.op.set(phase, t.name)
		n := 0
		if w.dst != nil {
			if _, err := w.dst.Exec("DELETE FROM temp.recovery_seen"); err != nil {
				return err
			}
		}
		unknown, err := recoverTable(ctx, tx, t.name, splitRecoveryColumns(t.columns), w.dst != nil, func(id int64, v []any) error {
			if err := w.begin(); err != nil {
				return err
			}
			if w.dst != nil {
				hash, err := recoveryRowHash(v)
				if err != nil {
					return err
				}
				result, err := w.batch.Exec("INSERT INTO temp.recovery_seen VALUES(?,?) ON CONFLICT DO NOTHING", id, hash)
				if err != nil {
					return err
				}
				inserted, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if inserted == 0 {
					return nil
				}
			}
			if err := t.handle(v); err != nil {
				return err
			}
			n++
			if w.dst == nil {
				if n%512 == 0 {
					w.op.batchDone()
				}
				return nil
			}
			w.count++
			if n%512 == 0 {
				w.op.tick()
			}
			if w.count >= 512 {
				return w.commit()
			}
			return nil
		})
		if err != nil {
			return err
		}
		if unknown {
			w.loss.Unknown[t.name] = true
		}
		if err = w.commit(); err != nil {
			return err
		}
		w.op.log("info", "storage.recovery", "table_checked", map[string]any{"retained": w.result.Tables[t.name].Count, "invalid": w.loss.Invalid[t.name], "expired": w.loss.Expired[t.name], "orphan": w.loss.Orphans[t.name], "unknown_loss": w.loss.Unknown[t.name]})
	}
	return nil
}
func splitRecoveryColumns(s string) []string {
	var parts []string
	start := 0
	for i, c := range s {
		if c == ',' {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}
func (w *recoveryWalk) accept(table, query string, v []any) (bool, error) {
	if w.batch != nil {
		r, err := w.batch.Exec(query, v...)
		if err != nil {
			return false, err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return false, err
		}
		if n == 0 {
			w.loss.Duplicates[table]++
			return false, nil
		}
		if n != 1 {
			return false, invalidRecoveryState("unexpected destination insert count")
		}
	}
	d := w.result.Tables[table]
	if err := d.add(v); err != nil {
		return false, err
	}
	w.result.Tables[table] = d
	return true, nil
}
func (w *recoveryWalk) invalid(table string) error { w.loss.Invalid[table]++; return nil }
func rawRecoveryJSON(v any) ([]byte, bool) {
	switch b := v.(type) {
	case []byte:
		return b, true
	case string:
		return []byte(b), true
	}
	return nil, false
}
func (w *recoveryWalk) request(v []any) error {
	const t = "requests"
	seq, ok := v[0].(int64)
	ns, valid := v[1].(int64)
	raw, blob := rawRecoveryJSON(v[2])
	if ok && seq > w.state.Sequence {
		return invalidRecoveryState("request exceeds sequence high-water mark")
	}
	var record storedUsageRecord
	if !ok || !valid || !blob || seq < 1 || ns <= 0 {
		return w.invalid(t)
	}
	members, verified := decodeRecoveryRequest(raw, &record, w.dst != nil, false)
	if !verified || record.Sequence != uint64(seq) {
		return w.invalid(t)
	}
	stamp := time.Unix(0, ns).UTC()
	if _, present := members["requested_at"]; !present {
		// Only an authorized copy can supply the one missing historical
		// timestamp, from the checked SQL column. No null, invalid or
		// conflicting explicit timestamp gets reinterpreted.
		w.correctedRequests++
		record.RequestedAt = stamp
		encoded, err := stamp.MarshalJSON()
		if err != nil {
			return err
		}
		// The verified object has required members and no timestamp or
		// folded alias. Insert only that member; never reserialize or
		// reorder stored fields, including opaque extension payloads.
		const field = `"requested_at":`
		start := bytes.IndexByte(raw, '{') + 1
		withTime := make([]byte, 0, len(raw)+len(field)+len(encoded)+1)
		withTime = append(withTime, raw[:start]...)
		withTime = append(withTime, field...)
		withTime = append(withTime, encoded...)
		withTime = append(withTime, ',')
		raw = append(withTime, raw[start:]...)
	} else if !record.RequestedAt.Equal(stamp) {
		return w.invalid(t)
	}
	var counts usageCounters
	counts.add(record)
	key := requestIdentity(record)
	w.allRequests.add(key, counts, record.LatencyNS, record.TTFTNS)
	if w.cutoff != 0 && ns < w.cutoff {
		w.loss.Expired[t]++
		return w.markExpiredParent(t, seq)
	}
	v[2] = raw
	ok, err := w.accept(t, "INSERT INTO requests(sequence,requested_at_ns,payload) VALUES(?,?,?) ON CONFLICT(sequence) DO NOTHING", v)
	if err != nil || !ok {
		return err
	}
	w.result.Totals.add(key, counts, record.LatencyNS, record.TTFTNS)
	if w.batch != nil {
		return updateMinuteAggregateSQLite(w.batch, record)
	}
	return nil
}
func (w *recoveryWalk) ownerLease(v []any) error {
	const table = "route_activity_owners"
	id, exactText := v[0].(string)
	heartbeat, exactInteger := v[1].(int64)
	// INTEGER affinity is not enforcement: SQLite orders nonnumeric
	// TEXT above numbers, so an invalid heartbeat otherwise never expires.
	// A real timestamp is positive integral Unix nanoseconds. Valid but
	// skewed historical clocks are retired, not treated as corruption.
	if !exactText || strings.TrimSpace(id) == "" || !utf8.ValidString(id) || strings.IndexFunc(id, unicode.IsControl) >= 0 ||
		!exactInteger || heartbeat <= 0 {
		return w.invalid(table)
	}
	// Even valid leases are temporary. The exclusive recovery owner cannot
	// be the previous execution, so a rebuilt store never copies leases.
	return nil
}

func (w *recoveryWalk) operation(v []any) error {
	const t = "route_activity"
	id, i := v[0].(string)
	owner, o := v[1].(string)
	start, s := v[2].(int64)
	finish, f := v[3].(int64)
	_, r := v[4].(string)
	stream, b := v[5].(int64)
	_, oc := v[6].(string)
	if !i || id == "" || !o || owner == "" || !s || start <= 0 || v[3] != nil && (!f || finish < start) || !r || !b || stream != 0 && stream != 1 || !oc {
		return w.invalid(t)
	}
	if w.cutoff != 0 && start < w.cutoff {
		w.loss.Expired[t]++
		return w.markExpiredParent(t, id)
	}
	_, err := w.accept(t, "INSERT INTO route_activity(id,owner_id,start_ns,finish_ns,route,stream,outcome) VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING", v)
	return err
}

type recoveryParentDisposition uint8

const (
	recoveryParentRetained recoveryParentDisposition = iota
	recoveryParentExpired
	recoveryParentUnknown
	recoveryParentAbsent
)

func expiredRecoveryParentTable(table string) string {
	if table == "requests" {
		return "temp.recovery_expired_requests"
	}
	return "temp.recovery_expired_operations"
}
func (w *recoveryWalk) markExpiredParent(table string, id any) error {
	_, err := w.batch.Exec("INSERT INTO "+expiredRecoveryParentTable(table)+" VALUES(?) ON CONFLICT DO NOTHING", id)
	return err
}

func (w *recoveryWalk) parent(table, key string, id any) (recoveryParentDisposition, error) {
	if w.batch == nil {
		return recoveryParentRetained, nil
	} // verification-only path checks all FKs
	var one int
	err := w.batch.QueryRow("SELECT 1 FROM "+table+" WHERE "+key+"=?", id).Scan(&one)
	if err == nil {
		return recoveryParentRetained, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return recoveryParentUnknown, err
	}
	err = w.batch.QueryRow("SELECT 1 FROM "+expiredRecoveryParentTable(table)+" WHERE id=?", id).Scan(&one)
	if err == nil {
		return recoveryParentExpired, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return recoveryParentUnknown, err
	}
	// The stage does not have the parent. If the underlying table walk
	// was incomplete, never turn an unproved source absence into an exact
	// orphan count. An observed invalid/missing parent in a completed
	// walk is an orphan without re-running a potentially broken index.
	if w.loss.Unknown[table] {
		return recoveryParentUnknown, nil
	}
	return recoveryParentAbsent, nil
}

func (w *recoveryWalk) retainChild(child string, parents ...recoveryParentDisposition) bool {
	// A child with a proven expired parent drops by age regardless of the
	// completeness of an independent relationship.
	for _, parent := range parents {
		if parent == recoveryParentExpired {
			w.loss.Expired[child]++
			return false
		}
	}
	for _, parent := range parents {
		if parent == recoveryParentUnknown {
			w.loss.Unknown[child] = true
			return false
		}
	}
	for _, parent := range parents {
		if parent == recoveryParentAbsent {
			w.loss.Orphans[child]++
			return false
		}
	}
	return true
}

func (w *recoveryWalk) event(v []any) error {
	const t = "route_activity_events"
	id, i := v[0].(string)
	ordinal, o := v[1].(int64)
	raw, ok := rawRecoveryJSON(v[2])
	var event activityEvent
	if !i || id == "" || !o || ordinal <= 0 || !ok || !recoveryObject(raw) || json.Unmarshal(raw, &event) != nil || event.Time.IsZero() || event.Event == "" {
		return w.invalid(t)
	}
	parent, err := w.parent("route_activity", "id", id)
	if err != nil {
		return err
	}
	if !w.retainChild(t, parent) {
		return nil
	}
	v[2] = raw
	_, err = w.accept(t, "INSERT INTO route_activity_events(operation_id,ordinal,payload) VALUES(?,?,?) ON CONFLICT(operation_id,ordinal) DO NOTHING", v)
	return err
}
func (w *recoveryWalk) link(v []any) error {
	const t = "route_activity_usage"
	id, i := v[0].(string)
	attempt, a := v[1].(int64)
	seq, s := v[2].(int64)
	if !i || id == "" || !a || attempt <= 0 || !s || seq <= 0 {
		return w.invalid(t)
	}
	operation, err := w.parent("route_activity", "id", id)
	if err != nil {
		return err
	}
	request, err := w.parent("requests", "sequence", seq)
	if err != nil {
		return err
	}
	if !w.retainChild(t, operation, request) {
		return nil
	}
	_, err = w.accept(t, "INSERT INTO route_activity_usage(operation_id,attempt,sequence) VALUES(?,?,?) ON CONFLICT(operation_id,sequence) DO NOTHING", v)
	return err
}
func (w *recoveryWalk) minute(v []any) error {
	const t = "minute_aggregates"
	k, valid := v[0].([]byte)
	ns, s := v[1].(int64)
	raw, ok := rawRecoveryJSON(v[2])
	var a minuteAggregate
	if !valid || !s || ns <= 0 || !ok || !decodeRecoveryAggregate(raw, &a, false) || a.Minute.IsZero() || !a.Minute.Equal(time.Unix(0, ns).UTC().Truncate(time.Minute)) || a.Minute.UnixNano() != ns || !bytes.Equal(k, aggregateIdentity(a)) || a.Requests == 0 {
		return w.invalid(t)
	}
	w.allMinutes.add(k, a.usageCounters, a.LatencyTotal, a.TTFTTotal)
	return nil
}
func verifyRecovered(path string, want recoveryExpected, op *recoverOp) error {
	return verifyRecoveredDSN(sqliteReadOnlyDSN(path), want, op)
}

// Only for the fingerprint-bound, unpublished stage or installed main
// under exclusive offline ownership, with no sidecars. An ordinary
// read-only WAL open could create SHM. Immutable here reads only this
// already bound private file, never an authoritative source/WAL pair.
func verifyClosedRecoveryMain(path string, want recoveryExpected, op *recoverOp) error {
	if err := requireBareRecoveryMain(path); err != nil {
		return err
	}
	err := verifyRecoveredDSN(sqliteReadOnlyDSN(path)+"&immutable=1", want, op)
	return errors.Join(err, requireBareRecoveryMain(path))
}

func verifyRecoveredDSN(dsn string, want recoveryExpected, op *recoverOp) error {
	return withRecoverySnapshotDSN(dsn, func(tx *sql.Tx) error {
		schema, st, err := readRecoveryLayout(tx)
		if err != nil {
			return err
		}
		if st.Policy != recoveryPolicyVersion {
			return invalidRecoveryState("staged retention policy")
		}
		bad, err := recoveryChecks(tx)
		if err != nil {
			return err
		}
		if bad {
			return errInvalidSQLiteHistory
		}
		if !currentRecoveryLayout(schema) {
			return invalidRecoveryState("stage table or index missing")
		}
		var leases int64
		if err = tx.QueryRow("SELECT count(*) FROM route_activity_owners NOT INDEXED").Scan(&leases); err != nil {
			return err
		}
		if leases != 0 {
			return invalidRecoveryState("unexpected recovered lease")
		}
		got := newRecoveryWalk(st, schema, nil, 0, op)
		if err = got.run(tx); err != nil {
			return err
		}
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(got.result)
		if got.correctedRequests != 0 || got.loss.hasDamage() || !got.consistentTotals() || !bytes.Equal(a, b) {
			return fmt.Errorf("%w: staged history or settings parity", errInvalidSQLiteHistory)
		}
		return nil
	})
}
