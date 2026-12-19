package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Use the released v0.7.1 predicates, independently of current retention.
// For executable evidence of those exact historical sources, run the
// integration-tagged pinned v0.7.1 test as well (not this equivalent SQL).
func fixtureStockBoundaryPrune(t *testing.T, fixture releasedUsageFixture, days int) {
	t.Helper()
	pruneAt := fixture.stamp.Add(-10*time.Second).AddDate(0, 0, days)
	cutoff := pruneAt.AddDate(0, 0, -days).UnixNano()
	recoveryFixtureTx(t, fixture.db, func(tx *sql.Tx) {
		recoveryFixtureExec(t, tx, "DELETE FROM requests WHERE requested_at_ns < ?", cutoff)
		recoveryFixtureExec(t, tx, "DELETE FROM minute_aggregates WHERE minute_ns < ?", cutoff)
		recoveryFixtureExec(t, tx, `DELETE FROM route_activity WHERE start_ns < ? AND
			(finish_ns IS NOT NULL OR owner_id NOT IN (SELECT id FROM route_activity_owners WHERE heartbeat_ns >= ?))`,
			cutoff, pruneAt.Add(-20*time.Second).UnixNano())
		recoveryFixtureExec(t, tx, `DELETE FROM route_activity_owners WHERE heartbeat_ns < ? AND
			id NOT IN (SELECT owner_id FROM route_activity WHERE finish_ns IS NULL)`, cutoff)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET last_prune_day=? WHERE id=1", pruneAt.Format(time.DateOnly))
	})
}

func testLegacyBoundaryOrdinaryOpen(t *testing.T, days int, prune func(*testing.T, releasedUsageFixture, int)) {
	t.Helper()
	stamp := time.Now().UTC().AddDate(0, 0, -days).Truncate(time.Minute).Add(40 * time.Second)
	fixture := seedReleasedUsageFixtureAt(t, "v0.7.1", stamp)
	identity := recoveryFixtureStat(t, fixture.path)
	// Untargeted fresh data and an existing linked operation keep the
	// fixture from passing by dropping/resetting the entire history.
	fresh := recoveryFixtureRecord(29, time.Now().UTC())
	recoveryFixtureTx(t, fixture.db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, fresh)
		recoveryFixtureOperation(t, tx, fresh)
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=81 WHERE id=1")
	})
	prune(t, fixture, days)
	if recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", fixture.record) != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates WHERE key=?", fixture.key) != 0 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 1 {
		t.Fatal("old pruner did not create the exact raw-survivor/absent-aggregate state")
	}
	recoveryFixtureIntegrity(t, fixture.db)
	store, err := openUsageStore(fixture.path, days)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	keep := int64(1)
	if days > 30 {
		keep = 0
	}
	if !os.SameFile(identity, recoveryFixtureStat(t, fixture.path)) ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", fixture.record) != keep ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != keep ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates WHERE key=?", fixture.key) != keep ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM pragma_table_info('store_state') WHERE name='retention_policy_version'") != 0 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates") != 1+keep ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=29 AND payload=?", recoveryFixtureJSON(t, fresh)) != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=29") != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT next_sequence=81 AND prices_json=? AND preferences_json=? FROM store_state",
			[]byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 ||
		len(recoveryFixtureArchives(t, fixture.path)) != 0 {
		t.Fatal("ordinary repair did not preserve in-window primary/settings/link state on same file")
	}
	if keep == 1 && recoveryFixtureInt(t, fixture.db, "SELECT json_extract(payload,'$.total_tokens') FROM minute_aggregates WHERE key=?", fixture.key) != 9 {
		t.Fatal("retained earliest aggregate did not use the verified original raw record")
	}
	recoveryFixtureIntegrity(t, fixture.db)
	if err = store.recordUsage(recoveryFixtureRecord(0, time.Now().UTC()), "", 0, nil); err != nil ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=82") != 1 {
		t.Fatalf("ordinary write on the same WAL did not resume: %v", err)
	}
}

func TestSQLiteLegacyBoundaryOrdinaryRetention(t *testing.T) {
	for _, days := range []int{7, 365} {
		t.Run(fmt.Sprint(days), func(t *testing.T) {
			testLegacyBoundaryOrdinaryOpen(t, days, fixtureStockBoundaryPrune)
		})
	}
}

func legacyBoundaryTestOp() *recoverOp {
	return &recoverOp{id: "synthetic-boundary", generation: "synthetic-boundary", start: time.Now(), attempt: 1}
}

func boundaryMatchingRequest(t *testing.T, fixture releasedUsageFixture, id uint64, stamp time.Time) storedUsageRecord {
	t.Helper()
	var record storedUsageRecord
	if err := json.Unmarshal(fixture.record, &record); err != nil {
		t.Fatal(err)
	}
	record.Sequence, record.RequestedAt = id, stamp
	return record
}

func prepareIndexedLegacyBoundary(t *testing.T, stamp time.Time) releasedUsageFixture {
	t.Helper()
	f := seedReleasedUsageFixtureAt(t, "v0.7.1", stamp)
	if err := applySharedActivityUpdate(f.db, sharedActivityAddIndex); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSQLiteLegacyBoundaryMixedCutoffAndExistingGroup(t *testing.T) {
	cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour).Truncate(time.Minute).Add(35 * time.Second)
	fixture := prepareIndexedLegacyBoundary(t, cutoff.Add(-time.Nanosecond))
	stays := boundaryMatchingRequest(t, fixture, 29, cutoff)
	present := recoveryFixtureRecord(30, cutoff.Add(-time.Nanosecond))
	present.ProviderModel = "independent-present"
	aged := recoveryFixtureRecord(31, cutoff.Add(-time.Nanosecond))
	aged.ProviderModel = "absent-entirely-expired"
	presentKey, _, err := minuteAggregateFor(present)
	if err != nil {
		t.Fatal(err)
	}
	agedKey, _, err := minuteAggregateFor(aged)
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureTx(t, fixture.db, func(tx *sql.Tx) {
		for _, r := range []storedUsageRecord{stays, present, aged} {
			recoveryFixturePut(t, tx, r)
			recoveryFixtureOperation(t, tx, r)
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=88 WHERE id=1")
		recoveryFixtureExec(t, tx, "DELETE FROM minute_aggregates WHERE key IN (?,?)", fixture.key, agedKey)
	})
	var before []byte
	if err = fixture.db.QueryRow("SELECT payload FROM minute_aggregates WHERE key=?", presentKey).Scan(&before); err != nil {
		t.Fatal(err)
	}
	want := recoveryFixtureJSON(t, stays)
	counts, err := legacyBoundaryAttempt(t.Context(), fixture.path, recoveryFixtureStat(t, fixture.path), cutoff, legacyBoundaryTestOp(), nil)
	if err != nil || counts.Requests != 2 || counts.Links != 2 || counts.Rebuilt != 1 {
		t.Fatalf("mixed cutoff committed %+v: %v", counts, err)
	}
	if recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=29 AND payload=?", want) != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=29") != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence IN (7,31)") != 0 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates WHERE key=?", agedKey) != 0 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates WHERE key=? AND payload=?", presentKey, before) != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT json_extract(payload,'$.requests') FROM minute_aggregates WHERE key=?", fixture.key) != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT next_sequence=88 AND last_prune_day IS NULL FROM store_state") != 1 {
		t.Fatal("targeted retention wrote present group/metadata, invented an expired aggregate, or lost inclusive cutoff history")
	}
	if err = pruneUsageRetention(t.Context(), fixture.db, cutoff.Add(30*24*time.Hour), "synthetic-boundary-normal"); err != nil {
		t.Fatal("normal catch-up after targeted expiry", err)
	}
	if recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests") != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=29") != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT json_extract(payload,'$.total_tokens') FROM minute_aggregates WHERE key=?", fixture.key) != 9 {
		t.Fatal("normal catch-up did not preserve exact partial-minute survivor")
	}
	recoveryFixtureIntegrity(t, fixture.db)
}

func TestSQLiteLegacyBoundaryConflictAndCancellation(t *testing.T) {
	for _, mode := range []string{"peer_same_key", "peer_reset", "peer_stock_prune", "peer_preferences", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			stamp := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute).Add(30 * time.Second)
			fixture := prepareIndexedLegacyBoundary(t, stamp)
			recoveryFixtureExec(t, fixture.db, "DELETE FROM minute_aggregates WHERE key=?", fixture.key)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hook := func() error {
				switch mode {
				case "peer_same_key":
					return foreignRetentionAppend(fixture.db, boundaryMatchingRequest(t, fixture, 0, stamp.Add(time.Second)))
				case "peer_reset":
					recoveryFixtureTx(t, fixture.db, func(tx *sql.Tx) {
						// Reset primary + linked detail and reuse sequence below the
						// old high-water on the same WAL during the verified scan.
						recoveryFixtureExec(t, tx, "DELETE FROM requests; DELETE FROM route_activity; DELETE FROM minute_aggregates")
						recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=0,last_prune_day=NULL WHERE id=1")
					})
					return foreignRetentionAppend(fixture.db, boundaryMatchingRequest(t, fixture, 0, stamp.Add(time.Second)))
				case "peer_stock_prune":
					fixtureStockBoundaryPrune(t, fixture, 7)
					return nil
				case "peer_preferences":
					_, err := fixture.db.Exec("UPDATE store_state SET preferences_json=? WHERE id=1", `{"request_page_size":47}`)
					return err
				default:
					cancel()
					return nil
				}
			}
			id := recoveryFixtureStat(t, fixture.path)
			counts, err := legacyBoundaryAttempt(ctx, fixture.path, id, usageRetentionCutoff(time.Now()), legacyBoundaryTestOp(), hook)
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("wanted canceled repair: %v", err)
				}
			} else {
				var code sqlite3.Error
				if !errors.As(err, &code) || code.ExtendedCode != sqlite3.ErrBusySnapshot {
					t.Fatalf("concurrent main write did not invalidate the exact proof: %v", err)
				}
			}
			if counts != (retentionCounts{}) || !os.SameFile(id, recoveryFixtureStat(t, fixture.path)) {
				t.Fatal("stale or canceled proof retained writes")
			}
			aggregates := recoveryFixtureInt(t, fixture.db, "SELECT coalesce(sum(json_extract(payload,'$.requests')),0) FROM minute_aggregates")
			switch mode {
			case "peer_same_key":
				if aggregates != 1 || recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests") != 2 {
					t.Fatal("stale install overwrote a peer accumulator")
				}
				if _, err = legacyBoundaryAttempt(t.Context(), fixture.path, id, usageRetentionCutoff(time.Now()), legacyBoundaryTestOp(), nil); !errors.Is(err, errRecoveryOfflineRequired) {
					t.Fatalf("fresh proof must refuse a present partial group, got %v", err)
				}
			case "peer_reset":
				if aggregates != 1 || recoveryFixtureInt(t, fixture.db, "SELECT next_sequence FROM store_state") != 1 ||
					recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=7") != 0 {
					t.Fatal("stale install reintroduced cleared history")
				}
			case "peer_stock_prune":
				if aggregates != 0 || recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=7") != 1 {
					t.Fatal("stale proof did not leave the stock prune result intact")
				}
			case "peer_preferences":
				if aggregates != 0 || recoveryFixtureInt(t, fixture.db, "SELECT json_extract(preferences_json,'$.request_page_size') FROM store_state") != 47 {
					t.Fatal("proof survived a critical settings change")
				}
			default:
				if aggregates != 0 || recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests") != 1 {
					t.Fatal("canceled attempt changed usage")
				}
			}
			recoveryFixtureIntegrity(t, fixture.db)
		})
	}
}

func TestSQLiteLegacyBoundaryRefusesUnprovedScopes(t *testing.T) {
	for _, mode := range []string{"nonboundary", "second_missing_minute", "present_mismatch", "extra_minute", "unknown_primary", "parent_cap", "link_cap"} {
		t.Run(mode, func(t *testing.T) {
			stamp := time.Now().UTC().Add(-31 * 24 * time.Hour).Truncate(time.Minute).Add(30 * time.Second)
			fixture := seedReleasedUsageFixtureAt(t, "v0.7.1", stamp)
			if mode != "second_missing_minute" {
				if err := applySharedActivityUpdate(fixture.db, sharedActivityAddIndex); err != nil {
					t.Fatal(err)
				}
			}
			recoveryFixtureTx(t, fixture.db, func(tx *sql.Tx) {
				if mode != "nonboundary" {
					recoveryFixtureExec(t, tx, "DELETE FROM minute_aggregates WHERE key=?", fixture.key)
				}
				later := recoveryFixtureRecord(29, stamp.Add(time.Minute))
				switch mode {
				case "nonboundary", "second_missing_minute":
					raw := recoveryFixtureJSON(t, later)
					recoveryFixtureExec(t, tx, "INSERT INTO requests VALUES(?,?,?)", later.Sequence, later.RequestedAt.UnixNano(), raw)
				case "present_mismatch":
					later.RequestedAt = stamp.Add(time.Second)
					recoveryFixturePut(t, tx, later)
					key, _, err := minuteAggregateFor(later)
					if err != nil {
						t.Fatal(err)
					}
					recoveryFixtureExec(t, tx, "UPDATE minute_aggregates SET payload=CAST(json_set(payload,'$.total_tokens',99) AS BLOB) WHERE key=?", key)
				case "extra_minute":
					later.RequestedAt = stamp.Add(-time.Minute)
					if err := updateMinuteAggregateSQLite(tx, later); err != nil {
						t.Fatal(err)
					}
				case "unknown_primary":
					recoveryFixturePut(t, tx, later)
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=CAST(json_set(payload,'$.future_accounting',1) AS BLOB) WHERE sequence=29")
				case "parent_cap":
					for i := 0; i < retentionBatchSize; i++ {
						r := boundaryMatchingRequest(t, fixture, uint64(100+i), stamp.Add(time.Second))
						recoveryFixtureExec(t, tx, "INSERT INTO requests VALUES(?,?,?)", r.Sequence, r.RequestedAt.UnixNano(), recoveryFixtureJSON(t, r))
					}
				case "link_cap":
					for i := 0; i < retentionBatchSize; i++ {
						id := fmt.Sprintf("synthetic-many-links-%d", i)
						recoveryFixtureExec(t, tx, "INSERT INTO route_activity(id,owner_id,start_ns,finish_ns,route,stream) VALUES(?,'old',?,?,'route',0)", id, stamp.UnixNano(), stamp.UnixNano())
						recoveryFixtureExec(t, tx, "INSERT INTO route_activity_usage VALUES(?,1,7)", id)
					}
				}
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=999 WHERE id=1")
			})
			identity := recoveryFixtureStat(t, fixture.path)
			reqs := recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests")
			aggs := recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates")
			links := recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage")
			s, err := openUsageStore(fixture.path, 30)
			if s != nil {
				_ = s.Close()
				t.Fatal("unproved boundary opened with mutations")
			}
			if mode == "second_missing_minute" &&
				recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM sqlite_schema WHERE name='route_activity_usage_sequence'") != 1 {
				t.Fatal("test did not exercise standard additive index persisting without repair")
			}
			if !errors.Is(err, errRecoveryOfflineRequired) || !os.SameFile(identity, recoveryFixtureStat(t, fixture.path)) ||
				recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests") != reqs ||
				recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates") != aggs ||
				recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage") != links ||
				recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", fixture.record) != 1 ||
				len(recoveryFixtureArchives(t, fixture.path)) != 0 {
				t.Fatalf("unproved boundary refusal changed live data: %v", err)
			}
		})
	}
}

func TestSQLiteLegacyBoundaryWriterRollsBackOnLateConflict(t *testing.T) {
	stamp := time.Now().UTC().Add(-31 * 24 * time.Hour).Truncate(time.Minute).Add(time.Second)
	fixture := prepareIndexedLegacyBoundary(t, stamp)
	cutoff := usageRetentionCutoff(time.Now()).UnixNano()
	// Inject a late SQLite uniqueness rejection after expiry has issued
	// its bounded writes. Production's DEFERRED writer would reject stale
	// proof earlier; this verifies a later write error is still atomic.
	var payload []byte
	if err := fixture.db.QueryRow("SELECT payload FROM minute_aggregates WHERE key=?", fixture.key).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	plan := legacyBoundaryPlan{
		minute: stamp.Truncate(time.Minute).UnixNano(), cutoff: cutoff,
		expired: []legacyBoundaryExpiry{{id: 7, stamp: stamp.UnixNano(), links: 1}},
		derived: []legacyBoundaryInsert{{key: string(fixture.key), payload: payload}},
	}
	tx, err := fixture.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	counts, applyErr := plan.apply(t.Context(), tx)
	var sqliteErr sqlite3.Error
	if !errors.As(applyErr, &sqliteErr) || sqliteErr.Code != sqlite3.ErrConstraint ||
		counts.Requests != 1 || counts.Links != 1 || counts.Rebuilt != 0 {
		t.Fatalf("expected late failure after early writes, got counts=%+v err=%v", counts, applyErr)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", fixture.record) != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 1 ||
		recoveryFixtureInt(t, fixture.db, "SELECT count(*) FROM minute_aggregates WHERE key=? AND payload=?", fixture.key, payload) != 1 {
		t.Fatal("rollback published partial expiry or altered an existing aggregate")
	}
}

func TestSQLiteLegacyBoundaryRequiresExplicitAccountingFields(t *testing.T) {
	for _, tc := range []struct {
		name, table, change string
	}{
		{"explicit-false-zero-and-optional-absence", "", ""},
		{"missing-failed-on-earliest", "earliest", "json_remove(payload,'$.failed')"},
		{"null-total-tokens-on-earliest", "earliest", "json_set(payload,'$.total_tokens',NULL)"},
		{"missing-failed-on-other-primary", "requests", "json_remove(payload,'$.failed')"},
		{"null-total-tokens-on-other-primary", "requests", "json_set(payload,'$.total_tokens',NULL)"},
		{"wrong-counter-type", "requests", "json_set(payload,'$.total_tokens','0')"},
		{"null-optional-cost-key", "requests", "json_set(payload,'$.cache_creation_5m_tokens',NULL)"},
		{"duplicate-consumed-primitive", "requests", `substr(payload,1,length(payload)-1) || ',"failed":false}'`},
		{"case-alias-consumed-primitive", "requests", `json_set(payload,'$.FAILED',false)`},
		{"missing-other-aggregate-counter", "minute_aggregates", "json_remove(payload,'$.total_tokens')"},
		{"null-other-aggregate-counter", "minute_aggregates", "json_set(payload,'$.failed_requests',NULL)"},
		{"unsupported-model-state-in-matching-pair", "coherent_pair", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stamp := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute).Add(20 * time.Second)
			f := prepareIndexedLegacyBoundary(t, stamp)
			first := boundaryMatchingRequest(t, f, 7, stamp)
			first.TotalTokens = 0
			later := storedUsageRecord{Sequence: 29, RequestedAt: stamp.Add(time.Minute), Attribution: attributionDirect}
			if tc.table == "coherent_pair" {
				// Leave the earliest gap eligible; the later request
				// and its minute agree on a state the writer never emits.
				later.ProviderModel, later.ProviderModelState = "fixture/model", "unrecognized"
			}
			laterKey, _, err := minuteAggregateFor(later)
			if err != nil {
				t.Fatal(err)
			}
			recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
				recoveryFixtureExec(t, tx, "UPDATE requests SET payload=? WHERE sequence=7", recoveryFixtureJSON(t, first))
				recoveryFixtureExec(t, tx, "DELETE FROM minute_aggregates WHERE key=?", f.key)
				recoveryFixturePut(t, tx, later)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=31 WHERE id=1")
				switch tc.table {
				case "", "coherent_pair":
				case "earliest":
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=CAST("+tc.change+" AS BLOB) WHERE sequence=7")
				case "requests":
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=CAST("+tc.change+" AS BLOB) WHERE sequence=29")
				case "minute_aggregates":
					recoveryFixtureExec(t, tx, "UPDATE minute_aggregates SET payload=CAST("+tc.change+" AS BLOB) WHERE key=?", laterKey)
				default:
					t.Fatal("unexpected fixture target", tc.table)
				}
			})
			var raw, present []byte
			if err = f.db.QueryRow("SELECT payload FROM requests WHERE sequence=7").Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err = f.db.QueryRow("SELECT payload FROM minute_aggregates WHERE key=?", laterKey).Scan(&present); err != nil {
				t.Fatal(err)
			}
			if tc.table == "coherent_pair" {
				// Inspect the exact strict read transaction separately;
				// the public error must not reveal its internal reason.
				err = withRecoverySnapshot(f.path, func(tx *sql.Tx) error {
					candidate, err := probeLegacyBoundary(tx, 31)
					if err != nil || !candidate {
						return fmt.Errorf("fixture did not qualify for strict legacy-boundary inspection: %v", err)
					}
					// No earliest aggregate is present, so the
					// first derived row is the malformed later one.
					_, err = compareLegacyBoundary(t.Context(), tx, 31, usageRetentionCutoff(time.Now().UTC()).UnixNano())
					if !errors.Is(err, errRecoveryOfflineRequired) || !errors.Is(err, errInvalidSQLiteHistory) ||
						!strings.Contains(err.Error(), "unverified derived usage row") {
						return fmt.Errorf("strict synthetic inspection did not refuse the later aggregate: %v", err)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			s, err := openUsageStore(f.path, 30)
			if tc.table == "" {
				if err != nil {
					t.Fatal("real optional omissions and explicit zeros/false must remain valid", err)
				}
				defer s.Close()
				if recoveryFixtureInt(t, s.db, "SELECT json_extract(payload,'$.requests') FROM minute_aggregates WHERE key=?", f.key) != 1 ||
					recoveryFixtureInt(t, s.db, "SELECT json_extract(payload,'$.total_tokens') FROM minute_aggregates WHERE key=?", f.key) != 0 ||
					recoveryFixtureInt(t, s.db, "SELECT json_extract(payload,'$.failed_requests') FROM minute_aggregates WHERE key=?", f.key) != 0 {
					t.Fatal("explicit zero/false did not produce exact, retained primary-derived value")
				}
			} else {
				if s != nil {
					_ = s.Close()
					t.Fatal("ordinary repair inferred a missing/malformed accounting value")
				}
				if tc.table == "coherent_pair" {
					if err == nil || !strings.Contains(err.Error(), "cause=unproven_offline_maintenance") ||
						strings.Contains(err.Error(), "unverified derived usage row") || strings.Contains(err.Error(), f.path) ||
						recoveryFixtureInt(t, f.db, "SELECT count(*) FROM requests WHERE sequence=29 AND payload=?", recoveryFixtureJSON(t, later)) != 1 {
						t.Fatalf("public boundary refusal leaked private details or changed the rejected row: %v", err)
					}
				}
				if !errors.Is(err, errRecoveryOfflineRequired) ||
					recoveryFixtureInt(t, f.db, "SELECT count(*) FROM minute_aggregates WHERE key=?", f.key) != 0 ||
					recoveryFixtureInt(t, f.db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", raw) != 1 ||
					recoveryFixtureInt(t, f.db, "SELECT count(*) FROM minute_aggregates WHERE key=? AND payload=?", laterKey, present) != 1 {
					t.Fatalf("failed exact accounting proof changed the source: %v", err)
				}
			}
		})
	}
}
