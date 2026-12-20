package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func releasedRequest(t *testing.T, fixture releasedUsageFixture, id uint64) storedUsageRecord {
	t.Helper()
	var record storedUsageRecord
	if err := json.Unmarshal(fixture.record, &record); err != nil {
		t.Fatal(err)
	}
	record.Sequence = id
	return record
}

func TestMigrationDashboardFromRequests(t *testing.T) {
	for _, count := range []int{1, 4097} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f := seedReleasedUsageFixture(t, "v0.7.1")
			recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
				if count == 1 {
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=json_set(payload,'$.extra_metadata',?)", strings.Repeat("a", 1<<20))
				}
				for i := 1; i < count; i++ {
					r := releasedRequest(t, f, uint64(i+7))
					r.Source = fmt.Sprint(i)
					recoveryFixturePut(t, tx, r)
				}
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=max(next_sequence,?)", count+6)
			})
			p := f.migrate(t)
			if recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM sqlite_schema WHERE name='minute_aggregates'") != 0 {
				t.Fatal("new database still has a minute table")
			}
			v, err := p.store.Overview(usageFilter{}, "minute")
			if err != nil || len(v.Series) != 1 || v.Series[0].Requests != uint64(count) || v.Series[0].TotalTokens != uint64(9*count) ||
				v.Summary != v.Series[0].usageCounters || v.Costs.PricedRequests != uint64(count) || v.Costs.TotalUSD <= 0 {
				t.Fatalf("wrong minute totals or pricing for %d requests: %+v, %v", count, v.Summary, err)
			}
		})
	}
}

func TestMigrationDetachedImport(t *testing.T) {
	now := time.Now().UTC()
	f := seedReleasedUsageFixtureAt(t, "v0.7.1", now.AddDate(0, 0, -7).Truncate(time.Minute).Add(40*time.Second))
	// The old pruner could drop a minute total while retaining its last request.
	recoveryFixtureExec(t, f.db, "DELETE FROM minute_aggregates")
	recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
		recoveryFixturePut(t, tx, recoveryFixtureRecord(1508, now.AddDate(0, 0, -365)))
		for seq := 8; seq <= 1507; seq++ {
			r := recoveryFixtureRecord(seq, now.Add(-time.Minute))
			recoveryFixturePut(t, tx, r)
			if seq == 8 {
				recoveryFixtureOperation(t, tx, r)
			}
		}
		recoveryFixtureExec(t, tx, "UPDATE route_activity SET finish_ns=NULL,outcome='' WHERE id=?", recoveryFixtureOperationID(8))
		recoveryFixtureExec(t, tx, "INSERT INTO route_activity_owners VALUES('fixture-owner',?)", now.UnixNano())
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=2000")
	})
	p := f.migrate(t)
	db := p.store.db
	if p.history.copied != 1501 || recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=1508") != 0 {
		t.Fatal("wrong import count or expired request retained")
	}
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=7 AND payload=?", f.record) != 1 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity") != 0 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_events WHERE operation_id=?", recoveryFixtureOperationID(7)) != 0 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_usage WHERE sequence=7") != 0 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity_owners") != 0 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=8") != 1 ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM store_state WHERE next_sequence=2000 AND prices_json IS ? AND preferences_json IS ?", []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
		t.Fatal("independent retained history mismatch")
	}
	recoveryFixtureIntegrity(t, db)
}

func TestMigrationRecoversReadableHistory(t *testing.T) {
	for _, kind := range []string{"aggregate", "missing", "orphan", "rows", "clock", "alias"} {
		t.Run(kind, func(t *testing.T) {
			f := seedReleasedUsageFixture(t, "v0.7.1")
			want := int64(1)
			switch kind {
			case "clock":
				recoveryFixtureExec(t, f.db, "UPDATE route_activity SET finish_ns=start_ns-1000000000")
			case "alias":
				recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
					recoveryFixturePut(t, tx, releasedRequest(t, f, 8))
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=json_set(payload,'$.route_attempt',2,'$.ROUTE_ATTEMPT',1) WHERE sequence=8")
				})
			case "aggregate":
				recoveryFixtureExec(t, f.db, "UPDATE minute_aggregates SET payload='bad'")
			case "missing":
				recoveryFixtureExec(t, f.db, "DELETE FROM minute_aggregates")
			case "orphan":
				recoveryFixtureExec(t, f.db, "PRAGMA foreign_keys=OFF")
				recoveryFixtureExec(t, f.db, "UPDATE route_activity_usage SET sequence=22")
			case "rows":
				want = 2
				recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
					for _, n := range []uint64{8, 9, 27} {
						r := releasedRequest(t, f, n)
						recoveryFixturePut(t, tx, r)
						recoveryFixtureOperation(t, tx, r)
					}
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload='bad' WHERE sequence=8")
					recoveryFixtureExec(t, tx, "UPDATE requests SET payload=json_remove(payload,'$.total_tokens') WHERE sequence=27")
					recoveryFixtureExec(t, tx, "UPDATE route_activity SET stream=9 WHERE id=?", recoveryFixtureOperationID(9))
					recoveryFixtureExec(t, tx, "UPDATE route_activity_events SET payload='bad' WHERE ordinal=1 AND operation_id=?", recoveryFixtureOperationID(7))
				})
			}
			plugin := f.migrate(t)
			for _, endpoint := range []string{"/dashboard", "/overview"} {
				resp := handleModelRouterManagement(plugin, pluginapi.ManagementRequest{Method: "GET", Path: modelRouterUsageBasePath + endpoint})
				if resp.StatusCode != 200 || bytes.Contains(resp.Body, []byte("History import skipped")) != (plugin.history.skipped > 0) ||
					kind == "rows" && !bytes.Contains(resp.Body, []byte("2 malformed requests")) {
					t.Fatal("incorrect migration warning", endpoint, resp.StatusCode)
				}
			}
			db := plugin.store.db
			recoveryFixtureIntegrity(t, db)
			if plugin.history.copied != want || recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence IN (7,9)") != want ||
				recoveryFixtureInt(t, db, "SELECT count(*) FROM store_state WHERE next_sequence=27 AND prices_json IS ? AND preferences_json IS ?", []byte(releasedUsageFixturePrices), releasedUsageFixturePrefs) != 1 {
				t.Fatal("wrong survivors, settings or derived totals")
			}

			if recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity") != 0 {
				t.Fatal("imported historical routing activity")
			}
		})
	}
}

func TestLegacySettingsBeforeHistory(t *testing.T) {
	f := seedReleasedUsageFixture(t, "v0.7.1")
	recoveryFixtureClose(t, f.db)
	err := readLegacyFile(t.Context(), f.path, true, func(q usageQuery) error {
		legacy, err := q.legacyLayout()
		if err != nil {
			return err
		}
		state, err := q.settings(legacy)
		if err != nil {
			return err
		}
		if state.Sequence != 27 || !legacy {
			t.Fatal("invalid legacy state")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMigrationLiveWritesBeforeHistoryAndReplay(t *testing.T) {
	resetModelRouterABIState(t)
	f := seedReleasedUsageFixture(t, "v0.7.1")
	recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
		for seq := 8; seq <= 160; seq++ {
			recoveryFixturePut(t, tx, recoveryFixtureRecord(seq, f.stamp))
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=200")
	})
	recoveryFixtureClose(t, f.db)
	paused := registerUpgradeFixture(t, f.path)
	u := paused.upgrade
	ctx := t.Context()
	err := u.withLegacy(ctx, f.path, func(q usageQuery) error {
		legacy, e := q.legacyLayout()
		if e != nil {
			return e
		}
		state, e := q.settings(legacy)
		if e != nil {
			return e
		}
		m := &usageImport{ID: u.id, Sequence: state.Sequence, Status: "pending", Destination: filepath.Join(upgradeDirectory(f.path), "usage.db")}
		if e = u.publish(ctx, f.path, m, state); e != nil {
			return e
		}
		store, e := openUsageStore(m.Destination)
		if e != nil {
			return e
		}
		if e = u.activate(ctx, m, store); e != nil {
			return e
		}
		p := modelRouterABIState.plugin
		p.HandleUsage(ctx, pluginapi.UsageRecord{Provider: "fixture", Model: "live", RequestedAt: time.Now().UTC(), Generate: true})
		activity, e := store.beginActivity("new", "new", false, time.Now())
		if e != nil {
			return e
		}
		if e = activity.finish("ok", time.Now()); e != nil {
			return e
		}
		prefs := defaultDashboardPreferences()
		prefs.RequestPageSize = 33
		if r := handleModelRouterManagement(p, pluginapi.ManagementRequest{Method: "PUT", Path: modelRouterUsageBasePath + "/preferences", Body: recoveryFixtureJSON(t, prefs)}); r.StatusCode != 200 {
			t.Fatal("edit blocked", r.StatusCode)
		}
		cfg := fmt.Sprintf("data_path: %q\nroutes: [{alias: available, models: [shared]}]", filepath.Join(t.TempDir(), "other.db"))
		if _, _, err := newModelRouterPlugin([]byte(cfg), p); !errors.Is(err, errUsageOwnerIdentity) {
			t.Fatalf("pending import allowed path change: %v", err)
		}
		if r := handleModelRouterManagement(p, pluginapi.ManagementRequest{Method: "POST", Path: modelRouterUsageBasePath + "/reset", Body: []byte(`{"confirm":"reset"}`)}); r.StatusCode != 423 {
			t.Fatal("reset admitted")
		}
		if recoveryFixtureInt(t, store.db, "SELECT min(sequence) FROM requests") != 201 {
			t.Fatal("live insert used reserved sequence")
		}
		recoveryFixtureExec(t, store.db, "CREATE TRIGGER refuse BEFORE INSERT ON requests WHEN NEW.sequence=140 BEGIN SELECT RAISE(ABORT,'write refused'); END")
		result := *m
		e = u.importRequests(ctx, store, q, &result)
		if e == nil || !strings.Contains(e.Error(), "write refused") || result.Status != "pending" || u.copied != 128 {
			t.Fatal("target error lost or misclassified", e, u.copied)
		}
		recoveryFixtureExec(t, store.db, "DROP TRIGGER refuse")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	resetModelRouterABIState(t)
	if err := os.Rename(f.path, f.path+".original"); err != nil {
		t.Fatal(err)
	}
	p := selectUpgradeFixture(t, f.path)
	if p.store == nil || !p.storageStatus().Pending || p.storageStatus().Locked || p.history.phase != "failed" || recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM requests") != 129 {
		t.Fatal("missing source blocked live storage or marked history complete")
	}
	resetModelRouterABIState(t)
	recoveryFixtureWriteNew(t, f.path, recoveryFixtureFile(t, f.path+".original"))
	p = selectUpgradeFixture(t, f.path)
	if p.store == nil || p.history.phase != "complete" {
		t.Fatal("did not finish on reload")
	}
	db := p.store.db
	prefs, err := p.store.QueryPreferences()
	if err != nil || prefs.RequestPageSize != 33 || recoveryFixtureInt(t, db, "SELECT count(*) FROM requests") != 155 || recoveryFixtureInt(t, db, "SELECT next_sequence FROM store_state") != 201 || recoveryFixtureInt(t, db, "SELECT count(*) FROM route_activity") != 1 {
		t.Fatal("lost settings, live data or duplicate history", err)
	}
	if err = p.store.ResetUsage(); err != nil {
		t.Fatal(err)
	}
	resetModelRouterABIState(t)
	p = selectUpgradeFixture(t, f.path)
	if recoveryFixtureInt(t, p.store.db, "SELECT count(*) FROM requests") != 0 {
		t.Fatal("reset replayed")
	}
}

func TestMigrationDamagedHistoryKeepsCommittedRequests(t *testing.T) {
	resetModelRouterABIState(t)
	f := seedReleasedUsageFixture(t, "v0.7.1")
	recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
		for seq := 8; seq <= 600; seq++ {
			recoveryFixturePut(t, tx, recoveryFixtureRecord(seq, f.stamp))
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=600")
	})
	size := recoveryFixtureInt(t, f.db, "PRAGMA page_size")
	page := recoveryFixtureInt(t, f.db, "SELECT rootpage FROM sqlite_schema WHERE name='requests'")
	recoveryFixtureClose(t, f.db)
	// Follow the rightmost table b-tree pointer to damage only the last request leaf.
	data := recoveryFixtureFile(t, f.path)
	for data[(page-1)*size] == 5 {
		page = int64(binary.BigEndian.Uint32(data[(page-1)*size+8:]))
	}
	if data[(page-1)*size] != 13 {
		t.Fatal("expected request leaf")
	}
	readable := int64(594) - int64(binary.BigEndian.Uint16(data[(page-1)*size+3:]))
	data[(page-1)*size] = 0
	if err := os.WriteFile(f.path, data, 0600); err != nil {
		t.Fatal(err)
	}
	p := selectUpgradeFixture(t, f.path)
	if p.history == nil || p.history.phase != "partial" || p.history.copied != readable {
		t.Fatalf("expected all %d readable rows before the damaged page", readable)
	}
	p.HandleUsage(t.Context(), pluginapi.UsageRecord{Provider: "fixture", Model: "live", RequestedAt: time.Now().UTC(), Generate: true})
	if recoveryFixtureInt(t, p.store.db, "SELECT max(sequence) FROM requests") != 601 {
		t.Fatal("tracking stopped")
	}
	resetModelRouterABIState(t)
	if err := os.Rename(f.path, f.path+".offline"); err != nil {
		t.Fatal(err)
	}
	p = selectUpgradeFixture(t, f.path)
	if p.history == nil || p.history.phase != "partial" || p.history.copied != 0 {
		t.Fatal("partial outcome lost on reload")
	}
	if r := handleModelRouterManagement(p, pluginapi.ManagementRequest{Method: "POST", Path: modelRouterUsageBasePath + "/reset", Body: []byte(`{"confirm":"reset"}`)}); r.StatusCode != 200 {
		t.Fatal("reset blocked", r.StatusCode)
	}
}

func TestMigrationDamagedActiveStoreKeepsRouting(t *testing.T) {
	resetModelRouterABIState(t)
	source := closedLegacyFixture(t)
	active := selectUpgradeFixture(t, source)
	path := active.store.path
	active.store.db.SetMaxIdleConns(0)
	if active.store.db.Stats().OpenConnections != 0 {
		t.Fatal("expected an idle fixture")
	}
	data := recoveryFixtureFile(t, path)
	data[0] = 0
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := active.store.Overview(usageFilter{}, "day"); err == nil || !active.storageStatus().Locked {
		t.Fatal("live damage went undetected", err)
	}
	if err := active.store.ResetUsage(); err == nil {
		t.Fatal("allowed reset of a damaged store")
	}
	resetModelRouterABIState(t)
	p := selectUpgradeFixture(t, source)
	status := p.storageStatus()
	route, err := p.RouteModel(t.Context(), pluginapi.ModelRouteRequest{RequestedModel: "available"})
	if err != nil || !route.Handled || p.store != nil || !status.Locked || status.Message != usageCorruptionWarning {
		t.Fatalf("damaged destination: route=%v status=%+v err=%v", route.Handled, status, err)
	}
	p.HandleUsage(t.Context(), pluginapi.UsageRecord{Provider: "fixture", Model: "ignored", RequestedAt: time.Now().UTC(), Generate: true})
	if !bytes.Equal(data, recoveryFixtureFile(t, path)) {
		t.Fatal("rewrote damaged store")
	}
}
