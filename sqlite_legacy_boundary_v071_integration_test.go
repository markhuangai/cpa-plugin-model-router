//go:build integration

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// Compile only a test entry point over the separate pinned release. No
// released implementation file is replaced or edited. The child directly
// calls the stock pruneSQLiteDatabase from that exact v0.7.1 checkout;
// it does not use a replica of the SQL or launch a provider/CPA service.
const legacyBoundaryStockTestSource = `package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFixtureCallReleasedBoundaryPruner(t *testing.T) {
	path := os.Getenv("ROUTER_BOUNDARY_FIXTURE_PATH")
	now, clockError := time.Parse(time.RFC3339Nano, os.Getenv("ROUTER_BOUNDARY_FIXTURE_NOW"))
	days, retentionError := strconv.Atoi(os.Getenv("ROUTER_BOUNDARY_FIXTURE_DAYS"))
	seq, sequenceError := strconv.ParseUint(os.Getenv("ROUTER_BOUNDARY_FIXTURE_SEQUENCE"), 10, 64)
	if path == "" || clockError != nil || retentionError != nil || sequenceError != nil || seq == 0 || (days != 7 && days != 365) {
		t.Fatal("missing synthetic stock-prune inputs")
	}
	db, err := sql.Open("sqlite3", sqliteDSN(path, "")+"&mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		t.Fatal("expected a precreated synthetic stock-format WAL", err)
	}
	var raw []byte
	var record storedUsageRecord
	if err := db.QueryRow("SELECT payload FROM requests WHERE sequence=?", seq).Scan(&raw); err != nil {
		t.Fatal("missing synthetic input", err)
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal("stock codec cannot decode the fixture", err)
	}
	if encoded, err := json.Marshal(record); err != nil || !bytes.Equal(encoded, raw) {
		t.Fatal("fixture bytes differ from stock version's encoder", err)
	}
	if err := pruneSQLiteDatabase(db, days, now, true); err != nil {
		t.Fatal(err)
	}
}
`

func TestSQLiteLegacyBoundaryWithPinnedV071Pruner(t *testing.T) {
	source := os.Getenv("MODEL_ROUTER_V071_SOURCE")
	if source == "" {
		t.Skip("set MODEL_ROUTER_V071_SOURCE to the clean exact v0.7.1 checkout")
	}
	root := verifiedV071FixtureSource(t, source)
	pruner := buildPinnedV071BoundaryPruner(t, root)
	for _, days := range []int{7, 365} {
		t.Run(strconv.Itoa(days), func(t *testing.T) {
			testLegacyBoundaryOrdinaryOpen(t, days, func(t *testing.T, f releasedUsageFixture, days int) {
				runPinnedV071BoundaryPruner(t, pruner, f.path, f.stamp, 7, days)
			})
		})
	}
	_ = verifiedV071FixtureSource(t, source) // old checkout remains immutable
}

func buildPinnedV071BoundaryPruner(t *testing.T, root string) string {
	t.Helper()
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOENV", "off")
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	entry := filepath.Join(dir, "fixture_entry_test.go")
	recoveryFixtureWriteNew(t, entry, []byte(legacyBoundaryStockTestSource))
	overlay := filepath.Join(dir, "overlay.json")
	virtual := filepath.Join(root, "zz_released_boundary_fixture_entry_test.go")
	if _, err := os.Lstat(virtual); !os.IsNotExist(err) {
		t.Fatal("fixture must add a virtual entry without replacing a release file", err)
	}
	recoveryFixtureWriteNew(t, overlay, recoveryFixtureJSON(t, map[string]map[string]string{"Replace": {virtual: entry}}))
	binary := filepath.Join(dir, "released-boundary")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	runSmokeCommand(t, root, "go", "test", "-overlay", overlay, "-c", "-o", binary, ".")
	return binary
}

func runPinnedV071BoundaryPruner(t *testing.T, binary, path string, stamp time.Time, seq uint64, days int) {
	t.Helper()
	pruneAt := stamp.Add(-10*time.Second).AddDate(0, 0, days)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "-test.v", "-test.run=^TestFixtureCallReleasedBoundaryPruner$", "-test.count=1")
	command.Dir = filepath.Dir(binary)
	command.Env = append(recoveryFixtureChildEnvironment(t),
		"ROUTER_BOUNDARY_FIXTURE_PATH="+path,
		"ROUTER_BOUNDARY_FIXTURE_NOW="+pruneAt.Format(time.RFC3339Nano),
		"ROUTER_BOUNDARY_FIXTURE_SEQUENCE="+strconv.FormatUint(seq, 10),
		"ROUTER_BOUNDARY_FIXTURE_DAYS="+strconv.Itoa(days))
	var logs smokeSyncBuffer
	command.Stdout, command.Stderr = &logs, &logs
	if err := command.Run(); err != nil {
		t.Fatalf("exact v0.7.1 fixture pruning failed or timed out: %v\n%s", err, logs.String())
	}
}
