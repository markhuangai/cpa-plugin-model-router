//go:build integration

package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSQLiteIsolatedReader(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "reader")
	runSmokeCommand(t, ".", "go", "build", "-o", bin, "./cmd/legacy-reader")
	original := readerBinary
	readerBinary = recoveryFixtureFile(t, bin)
	defer func() { readerBinary = original }()
	// A bad header can fail during connection setup, before the first query.
	bad := filepath.Join(t.TempDir(), "damaged.db")
	recoveryFixtureWriteNew(t, bad, []byte("not a SQLite database"))
	if err := readIsolated(t.Context(), bad, func(usageQuery) error {
		t.Fatal("invalid source reached migration")
		return nil
	}); !sqliteNotDatabase(err) {
		t.Fatalf("lost SQLite startup error: %v", err)
	}

	f := seedReleasedUsageFixture(t, "v0.7.1")
	recoveryFixtureExec(t, f.db, "PRAGMA journal_mode=WAL")
	recoveryFixtureTx(t, f.db, func(tx *sql.Tx) {
		for seq := 8; seq <= 160; seq++ {
			recoveryFixturePut(t, tx, recoveryFixtureRecord(seq, f.stamp))
		}
		recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=200, prices_json=zeroblob(0), preferences_json=NULL")
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload='bad' WHERE sequence=150")
		recoveryFixtureExec(t, tx, "UPDATE requests SET payload=json_set(payload,'$.extra_metadata',hex(zeroblob(65536))) WHERE sequence=145")
	})
	ctx := t.Context()
	u := newUsageUpgrade(f.path)
	child, kill := context.WithCancel(ctx)
	defer kill()
	m := &usageImport{ID: u.id, Sequence: 200, Status: "pending", Destination: filepath.Join(upgradeDirectory(f.path), "usage.db")}
	var store *usageStore
	err := readIsolated(child, f.path, func(q usageQuery) error {
		state, e := q.settings(true)
		if e != nil {
			return e
		}
		if e = u.publish(ctx, f.path, m, state); e != nil {
			return e
		}
		store, e = openUsageStore(m.Destination)
		if e != nil {
			return e
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		})
		if recoveryFixtureInt(t, store.db, "SELECT count(*) FROM store_state WHERE prices_json IS zeroblob(0) AND preferences_json IS NULL") != 1 {
			t.Fatal("changed SQLite storage classes")
		}
		return u.importRequests(ctx, store, func(query string, n int, visit func([]any) error) error {
			return q(query, n, func(v []any) error {
				if v[0] == int64(135) {
					if u.copied != 128 {
						t.Fatal("first batch not committed")
					}
					p := &modelRouterPlugin{store: store}
					p.config.Enabled = true
					p.HandleUsage(ctx, pluginapi.UsageRecord{Provider: "fixture", Model: "live", RequestedAt: time.Now().UTC(), Generate: true})
					kill()
				}
				return visit(v)
			})
		}, m)
	})
	if !errors.Is(err, errReaderStream) || m.Status != "pending" || recoveryFixtureInt(t, store.db, "SELECT count(*) FROM requests WHERE sequence=201") != 1 {
		t.Fatal("interruption lost live write or completed history", err)
	}
	err = readIsolated(ctx, f.path, func(q usageQuery) error {
		if _, err := q.legacyLayout(); err != nil {
			return err
		}
		recoveryFixtureExec(t, f.db, "UPDATE store_state SET prices_json='bad'")
		if _, err := q.settings(true); err != nil {
			return err
		}
		return u.importRequests(ctx, store, q, m)
	})
	if err != nil || m.Status != "complete" || m.Skipped != 1 || recoveryFixtureInt(t, store.db, "SELECT count(*) FROM requests") != 154 {
		t.Fatal("incorrect replay", err, m.Status, m.Skipped)
	}
	err = readIsolated(ctx, f.path, func(q usageQuery) error { _, err := q.settings(true); return err })
	if err == nil || errors.Is(err, errReaderStream) {
		t.Fatal("expected invalid settings rejection", err)
	}
	t.Setenv("TMPDIR", bin)
	if os.TempDir() == bin && !errors.Is(readIsolated(ctx, f.path, nil), errReaderStart) {
		t.Fatal("missing execution failure")
	}
}
