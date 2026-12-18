package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
)

func recoveryFixtureStageOverflowRecord() storedUsageRecord {
	r := recoveryFixtureRecord(7, recoveryFixtureNow.Add(-time.Minute))
	// Deliberate overflow-page stress, not a real key or a representative
	// production payload. Only the request owns these bytes, not its totals.
	r.MaskedAPIKey = strings.Repeat("z", 256*1024)
	return r
}

func TestSQLiteRecoveryActualStageWriteFullLeavesSourceIntact(t *testing.T) {
	set := recoveryFixtureMakeWALFixture(t, recoveryWALStageFullFixture)
	path := set.install(t)

	// A clean reader observes the committed WAL and lets SQLite establish
	// its read mark before fingerprinting the quiescent files. The SHM is
	// transient across different opens, but it must stay in place and
	// unmodified by the failed *destination* write in this controlled run.
	source, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	source.SetMaxOpenConns(1)
	defer func() { _ = source.Close() }()
	payloadBytes := recoveryFixtureInt(t, source, "SELECT length(payload) FROM requests WHERE sequence = 7")
	if payloadBytes < 256*1024 || recoveryFixtureInt(t, source, "SELECT count(*) FROM requests") != 2 {
		t.Fatal("source does not contain the expected healthy WAL-only overflow record")
	}
	recoveryFixtureIntegrity(t, source)
	recoveryFixtureClose(t, source)

	type savedFile struct {
		suffix string
		body   []byte
		info   os.FileInfo
	}
	var before []savedFile
	for _, suffix := range []string{"", "-wal", "-shm"} {
		name := path + suffix
		before = append(before, savedFile{suffix, recoveryFixtureFile(t, name), recoveryFixtureStat(t, name)})
	}
	if !bytes.Equal(before[0].body, set.main) || !bytes.Equal(before[1].body, set.wal) {
		t.Fatal("source main or WAL changed during independent read-only preflight")
	}

	armed := false
	promoted := false
	db, err := openVerifiedUsageDatabaseWithHooks(path, recoveryFixtureNow, func(phase string) error {
		switch phase {
		case "ready", "moved-main", "moved-wal", "moved-shm", "installed", "verified":
			promoted = true
		}
		return nil
	}, "", func(stage *sql.DB) error {
		// Never synthesize or return an SQLITE_FULL from the hook. It
		// only caps an initialized stage on the same SQLite connection
		// that will later attempt real INSERTs into the requests table.
		var pages, unused, pageSize, sourceWatermark int64
		checks := []struct {
			query string
			dest  *int64
		}{
			{"SELECT next_sequence FROM store_state", &sourceWatermark},
			{"PRAGMA main.page_count", &pages},
			{"PRAGMA main.freelist_count", &unused},
			{"PRAGMA main.page_size", &pageSize},
		}
		for _, check := range checks {
			if err := stage.QueryRow(check.query).Scan(check.dest); err != nil {
				return fmt.Errorf("prepare stage page-cap fixture: %w", err)
			}
		}
		if pages <= 0 || pageSize <= 0 || sourceWatermark != 81 || payloadBytes <= (unused+1)*pageSize {
			return fmt.Errorf("stage page-cap fixture does not force an overflow allocation")
		}
		var limit int64
		if err := stage.QueryRow(fmt.Sprintf("PRAGMA main.max_page_count = %d", pages)).Scan(&limit); err != nil {
			return fmt.Errorf("set stage page cap: %w", err)
		}
		if limit != pages {
			return fmt.Errorf("SQLite did not accept stage page cap: got %d, want %d", limit, pages)
		}
		armed = true
		return nil
	})
	if db != nil {
		recoveryFixtureClose(t, db)
		t.Fatal("served a handle after a destination SQLite write failed")
	}
	var full sqlite3.Error
	if !armed || !errors.As(err, &full) || full.Code != sqlite3.ErrFull || promoted {
		t.Fatalf("expected genuine staged SQLITE_FULL before stage readiness or promotion, armed=%t promoted=%t err=%v", armed, promoted, err)
	}
	for _, file := range before {
		name := path + file.suffix
		if !os.SameFile(file.info, recoveryFixtureStat(t, name)) || !bytes.Equal(file.body, recoveryFixtureFile(t, name)) {
			t.Fatalf("FULL moved or rewrote source %q", file.suffix)
		}
	}
	if _, err := os.Lstat(path + "-journal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected source rollback journal after destination fault: %v", err)
	}
	if len(recoveryFixtureArchives(t, path)) != 0 {
		t.Fatal("stage FULL moved source into quarantine")
	}
	var marker struct{ Phase string }
	if err := json.Unmarshal(recoveryFixtureFile(t, recoveryMarkerName(path)), &marker); err != nil || marker.Phase != "copying" {
		t.Fatalf("stage FULL advanced durable recovery past copying: phase=%q err=%v", marker.Phase, err)
	}

	// Retry without the page cap. No accepted row may be discarded, and
	// genuine source damage must not be inferred from a stage I/O failure.
	recovered := recoveryFixtureVerified(t, path, recoveryFixtureNow)
	recoveryFixtureParity(t, recovered, map[int]storedUsageRecord{
		3: recoveryFixtureRecord(3, recoveryFixtureNow.Add(-30*24*time.Hour)),
		7: recoveryFixtureStageOverflowRecord(),
	})
	recoveryFixtureIntegrity(t, recovered)
	recoveryFixtureClose(t, recovered)
	// A resume retains the original even after successfully rechecking it.
	// The staged SQLITE_FULL is not falsely described as source damage.
	original := recoveryFixtureOnlyArchive(t, path, set.main)
	receipt, err := decodeRecoveryFile(filepath.Join(filepath.Dir(original), "verified.json"))
	if err != nil || receipt == nil || receipt.Damaged || len(receipt.MissingOriginals) != 0 ||
		!bytes.Equal(recoveryFixtureFile(t, original+"-wal"), set.wal) {
		t.Fatalf("resumed operational failure lost the original or fabricated damage: %v", err)
	}
}
