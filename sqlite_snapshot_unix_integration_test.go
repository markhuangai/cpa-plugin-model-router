//go:build integration && cgo && (linux || darwin)

package main

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func checkLegacyRuntime(t *testing.T, image legacyImage, live, detached string, logs *bytes.Buffer) {
	t.Helper()
	for _, probe := range []string{"symbol_origin_mismatch", "incompatible_sqlite_build", "incompatible_thread_mode", "unsupported_vfs", "failed_cleanup", "contention", "extended_code", "readonly_step"} {
		o := newSnapshotObservation(diagnosticOperationID(), time.Now().Add(time.Second))
		o.peers = image.peers
		err := probeLegacyRuntime(image, live, detached, probe, o)
		if err == nil {
			t.Fatalf("accepted %s", probe)
		}
		o.emit("failed", err)
		event := snapshotLog(t, logs, o.id, "failed")
		if event["next_action"] == nil {
			t.Fatalf("no corrective action for %s", probe)
		}
		if probe != "failed_cleanup" && event["cleanup"] != "complete" {
			t.Fatalf("unexpected cleanup failure for %s", probe)
		}
		if probe == "unsupported_vfs" && event["observed_vfs"] != "unsupported" {
			t.Fatal("unsupported VFS not observed")
		}
		switch probe {
		case "readonly_step":
			var e sqlite3.Error
			if errors.Is(err, errLegacyCleanup) || !errors.As(err, &e) || e.Code != sqlite3.ErrReadonly || event["sqlite_code"] != float64(sqlite3.ErrReadonly) || event["sqlite_extended_code"] != float64(e.ExtendedCode) || event["cause"] != "permission_denied" || event["next_action"] != "check_snapshot_permissions" || event["observed_journal_mode"] != "wal" {
				t.Fatalf("backup step error misclassified: %v", err)
			}
		case "contention":
			if !errors.Is(err, errUsageOwnerBusy) || event["cause"] != probe || event["sqlite_code"] != float64(sqlite3.ErrBusy) {
				t.Fatal("lost contention diagnostic")
			}
		case "extended_code":
			var sqliteErr sqlite3.Error
			if !errors.As(err, &sqliteErr) || sqliteErr.ExtendedCode != sqlite3.ErrConstraintPrimaryKey || event["sqlite_code"] != float64(sqlite3.ErrConstraint) || event["sqlite_extended_code"] != float64(sqlite3.ErrConstraintPrimaryKey) {
				t.Fatal("lost SQLite extended error")
			}
		case "failed_cleanup":
			if !errors.Is(err, errLegacyCleanup) || event["cause"] != probe || event["cleanup"] != "failed" || event["sqlite_code"] != float64(sqlite3.ErrBusy) {
				t.Fatal("lost busy close evidence")
			}
		default:
			if !errors.Is(err, errLegacyOwner) || event["cause"] != probe || event["compatibility_decision"] != "rejected" {
				t.Fatalf("wrong rejection for %s: %v", probe, err)
			}
		}
	}
}
