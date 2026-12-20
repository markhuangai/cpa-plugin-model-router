//go:build integration && cgo && (linux || darwin)

package main

import (
	"errors"
	"testing"

	"github.com/mattn/go-sqlite3"
)

func checkLegacyRuntime(t *testing.T, image legacyImage, detached string) {
	for probe, want := range map[string]error{"symbol_origin_mismatch": errLegacySymbols, "incompatible_sqlite_build": errLegacyBuild, "incompatible_thread_mode": errLegacyThread, "unsupported_vfs": errLegacyVFS, "failed_cleanup": errLegacyCleanup, "contention": errUsageOwnerBusy} {
		if err := probeLegacyRuntime(image, detached, probe); !errors.Is(err, want) {
			t.Fatalf("wrong rejection for %s: %v", probe, err)
		}
	}
	var sqliteErr sqlite3.Error
	if err := probeLegacyRuntime(image, detached, "extended_code"); !errors.As(err, &sqliteErr) || sqliteErr.ExtendedCode != sqlite3.ErrConstraintPrimaryKey {
		t.Fatal("lost SQLite extended error", err)
	}
}
