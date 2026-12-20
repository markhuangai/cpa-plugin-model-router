//go:build integration && cgo && (linux || darwin || windows)

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func exerciseNativeSnapshots(t *testing.T, release []byte) {
	t.Run("unreleased_peer", exerciseUnreleasedPeer)
	layouts := []string{"local", "fallback", "reload", "locks", "lifecycle"}
	if runtime.GOOS == "linux" {
		layouts = append(layouts, "wrong-digest")
	}
	for _, layout := range layouts {
		t.Run(layout, func(t *testing.T) {
			root := t.TempDir()
			if layout == "locks" {
				runSmokeCommand(t, ".", "go", "build", "-o", filepath.Join(root, "reader"), "./cmd/legacy-reader")
			}
			library := filepath.Join(root, "release.bin")
			recoveryFixtureWriteNew(t, library, release)
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "-test.run=^TestSQLiteLegacySnapshotChild$", "-test.count=1")
			cmd.Dir = root
			cmd.Env = append(recoveryFixtureChildEnvironmentAt(t, root), "ROUTER_SNAPSHOT_FIXTURE="+layout)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("snapshot child: %v: %s", err, out)
			}
			if layout == "wrong-digest" {
				return
			}
			root = filepath.Join(root, "run")
			// Independent inspection after the released library has shut down.
			checkSnapshotRecords(t, filepath.Join(root, "usage.db"), 2)
			if layout == "lifecycle" {
				m, e := selectedUsage(filepath.Join(root, "usage.db"))
				if e != nil {
					t.Fatal(e)
				}
				checkSnapshotRecords(t, m.Destination, 1)
			}
		})
	}
}

func checkSnapshotRecords(t *testing.T, path string, want int64) {
	t.Helper()
	db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer recoveryFixtureClose(t, db)
	recoveryFixtureIntegrity(t, db)
	if recoveryFixtureInt(t, db, "SELECT count(*) FROM pragma_foreign_key_check") != 0 {
		t.Fatal("foreign key violation")
	}
	if want == 2 && recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=2 AND json_extract(payload,'$.provider_model')='snapshot-late'") != 1 {
		t.Fatal("missing late write")
	}
	if recoveryFixtureInt(t, db, "SELECT next_sequence FROM store_state WHERE id=1") != want ||
		recoveryFixtureInt(t, db, "SELECT count(*) FROM requests") != want ||
		want > 0 && recoveryFixtureInt(t, db, "SELECT count(*) FROM requests WHERE sequence=1 AND json_extract(payload,'$.provider_model')='snapshot-first'") != 1 {
		t.Fatalf("incorrect snapshot contents, want %d records", want)
	}
}

func TestSQLiteLegacySnapshotChild(t *testing.T) {
	layout := os.Getenv("ROUTER_SNAPSHOT_FIXTURE")
	if layout == "" {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	data := recoveryFixtureFile(t, filepath.Join(cwd, "release.bin"))
	if fmt.Sprintf("%x", sha256.Sum256(data)) != publishedLegacyDigest() {
		t.Fatal("unexpected fixture library")
	}
	root := filepath.Join(cwd, "run")
	if err := createRecoveryDirectory(root); err != nil {
		t.Fatal(err)
	}
	shadow := filepath.Join(root, "plugins", ".shadow")
	if layout == "fallback" {
		shadow = filepath.Join(root, "cache", "fixture")
	}
	if err := os.MkdirAll(shadow, 0700); err != nil {
		t.Fatal(err)
	}
	prefix := "cliproxy-plugin-model-router-"
	if layout == "reload" {
		prefix += "reload-177-2-"
	}
	library := filepath.Join(shadow, prefix+publishedLegacyDigest()[:32]+sharedLibraryExtension())
	// An inert byte after the ELF image changes the digest without changing the mapped code.
	if layout == "wrong-digest" && runtime.GOOS == "linux" {
		data = append(data, 0)
	}
	recoveryFixtureWriteNew(t, library, data)
	source := filepath.Join(root, "usage.db")
	if owners, peers, err := storagePeers(); err != nil || peers != 0 || len(owners) != 0 {
		t.Fatal("unexpected owner")
	}
	owner, err := loadLegacyFixture(library)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := owner.shutdown(); err != nil {
			t.Error(err)
		}
	}()
	if layout == "wrong-digest" {
		owners, _, err := storagePeers()
		if err != nil || len(owners) != 1 || !owners[0].mappedFile(recoveryFixtureStat(t, library)) || legacyOwnerCheck(owners[0].verify()) != "digest_mismatch" {
			t.Fatal("incorrect image digest was not rejected")
		}
		return
	}
	detached := filepath.Join(root, "rollback.db")
	db, err := sql.Open("sqlite3", detached)
	if err != nil {
		t.Fatal(err)
	}
	recoveryFixtureExec(t, db, "PRAGMA journal_mode=DELETE")
	recoveryFixtureExec(t, db, "CREATE TABLE store_state(id INTEGER PRIMARY KEY,next_sequence INTEGER)")
	recoveryFixtureExec(t, db, "INSERT INTO store_state VALUES(1,0)")
	recoveryFixtureClose(t, db)
	owners, err := legacyReaders()
	if err != nil || len(owners) != 1 {
		t.Fatal(err)
	}
	image := owners[0]
	if err = image.read(t.Context(), detached, func(usageQuery) error { return nil }); !errors.Is(err, errLegacyJournal) {
		t.Fatal("accepted rollback journal", err)
	}
	cfg := lifecycleRequest{ConfigYAML: []byte(fmt.Sprintf("data_path: %q\nretention_days: 365\n", source)), SchemaVersion: registrationSchemaVersion}
	if err = owner.call(pluginabi.MethodPluginRegister, cfg); err != nil {
		t.Fatal(err)
	}
	write := func(model string) {
		t.Helper()
		if err := owner.call(pluginabi.MethodUsageHandle, pluginapi.UsageRecord{Provider: "fixture", Model: model, RequestedAt: time.Now().UTC(), Generate: true}); err != nil {
			t.Fatal(err)
		}
	}
	write("snapshot-first")
	if wal, err := os.Lstat(source + "-wal"); err != nil || wal.Size() == 0 {
		t.Fatal("expected an active WAL")
	}
	owners, err = legacyReaders()
	if err != nil || len(owners) != 1 || owners[0] != image {
		t.Fatal(err)
	}
	wrong := image
	wrong.base++
	if !errors.Is(wrong.verify(), errLegacyOwner) {
		t.Fatal("accepted incorrect mapped image")
	}
	if layout == "lifecycle" {
		exerciseUpgradeLifecycle(t, source)
		write("snapshot-late")
		return
	}
	if layout == "locks" {
		again, err := loadLegacyFixture(library)
		if err != nil || again.handle != owner.handle {
			t.Fatal("reloading the same artifact changed the owner")
		}
		readerBinary = recoveryFixtureFile(t, filepath.Join(cwd, "reader"))
		exerciseSnapshotLocks(t, root, source, image, write)
		return
	}
	checkLegacyRuntime(t, image, detached)
	if err := image.read(t.Context(), source, func(q usageQuery) error {
		legacy, err := q.legacyLayout()
		if err != nil {
			return err
		}
		state, err := q.settings(legacy)
		if err != nil || state.Sequence != 1 {
			t.Fatalf("state: %v %d", err, state.Sequence)
		}
		write("snapshot-late")
		v, err := q.singleton("SELECT sequence,requested_at_ns,payload FROM requests", 3)
		if err != nil {
			return err
		}
		if r, ok := decodeStoredUsage(v[0], v[1], v[2]); !ok || r.Sequence != 1 {
			t.Fatal("invalid pinned request")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	duplicate := filepath.Join(root, "cliproxy-plugin-model-router-reload-177-3-"+publishedLegacyDigest()[:32]+sharedLibraryExtension())
	recoveryFixtureWriteNew(t, duplicate, data)
	wrong = image
	wrong.path, err = filepath.Rel(cwd, duplicate)
	if err != nil {
		t.Fatal(err)
	}
	if err = wrong.verify(); !errors.Is(err, errLegacyOwner) || legacyOwnerCheck(err) != "mapping_mismatch" {
		t.Fatal("wrong result for a byte-identical file outside the resident mapping", err)
	}
	wrong.path += ".missing"
	if err = wrong.verify(); !errors.Is(err, errLegacyOwner) || legacyOwnerCheck(err) != "shadow_missing" {
		t.Fatal("wrong result for a missing shadow file", err)
	}
	if _, err = loadLegacyFixture(duplicate); err != nil {
		t.Fatal(err)
	}
	if owners, err = legacyReaders(); err != nil || len(owners) != 2 {
		t.Fatal("expected two independently verified copies", err)
	}
	if layout == "local" && runtime.GOOS == "linux" {
		unknown := filepath.Join(root, "cliproxy-plugin-model-router-unknown.so")
		recoveryFixtureWriteNew(t, unknown, append(data, 0))
		if _, err = loadLegacyFixture(unknown); err != nil {
			t.Fatal(err)
		}
		if _, err = legacyReaders(); !errors.Is(err, errLegacyDigest) {
			t.Fatal("accepted a mixed group with an unknown owner", err)
		}
	}
}

func exerciseUnreleasedPeer(t *testing.T) {
	root := t.TempDir()
	library := filepath.Join(root, "cliproxy-plugin-model-router-unreleased"+sharedLibraryExtension())
	runSmokeCommand(t, ".", "go", "build", "-buildmode=c-shared", "-ldflags", "-X main.pluginVersion=9.90.3", "-o", library, ".")
	digest, err := sha256File(library)
	if err != nil || digest == "" {
		t.Fatal("missing peer digest", err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestSQLiteUnreleasedPeerChild$", "-test.count=1")
	cmd.Dir = root
	cmd.Env = append(recoveryFixtureChildEnvironmentAt(t, root), "ROUTER_UPDATED_PEER="+digest)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("peer child: %v: %s", err, out)
	}
	path := filepath.Join(root, "current.db")
	store, err := openUsageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	recoveryFixtureIntegrity(t, store.db)
	if recoveryFixtureInt(t, store.db, "SELECT count(*) FROM requests") != 2 || recoveryFixtureInt(t, store.db, "SELECT next_sequence FROM store_state") != 2 {
		t.Fatal("clean restart lost current history")
	}
}

func TestSQLiteUnreleasedPeerChild(t *testing.T) {
	expected := os.Getenv("ROUTER_UPDATED_PEER")
	if expected == "" {
		return
	}
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	library := filepath.Join(root, "cliproxy-plugin-model-router-unreleased"+sharedLibraryExtension())
	if digest, err := sha256File(library); err != nil || digest != expected {
		t.Fatal("wrong peer fixture")
	}
	path := filepath.Join(root, "current.db")
	if err = absentRecoveryFile(path); err != nil {
		t.Fatal(err)
	}
	resetModelRouterABIState(t)
	p := registerUpgradeFixture(t, path)
	p.HandleUsage(t.Context(), pluginapi.UsageRecord{Provider: "fixture", Model: "first", RequestedAt: time.Now().UTC(), Generate: true})
	if err = p.quiesce(); err != nil {
		t.Fatal(err)
	}
	original := recoveryFixtureStat(t, path)
	peer, err := loadLegacyFixture(library)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := peer.shutdown(); err != nil {
			t.Error(err)
		}
	}()
	cfg := lifecycleRequest{ConfigYAML: []byte(fmt.Sprintf("data_path: %q\n", path)), SchemaVersion: registrationSchemaVersion}
	if err = peer.call(pluginabi.MethodPluginRegister, cfg); err != nil {
		t.Fatal(err)
	}
	if err = peer.call(pluginabi.MethodUsageHandle, pluginapi.UsageRecord{Provider: "fixture", Model: "second", RequestedAt: time.Now().UTC(), Generate: true}); err != nil {
		t.Fatal(err)
	}
	owners, _, err := storagePeers()
	if err != nil || len(owners) != 1 || !owners[0].unreleased {
		t.Fatal("fixture must hold the current store", err)
	}
	var blocked *modelRouterPlugin
	for _, mode := range []string{"re-register", "fresh"} {
		if mode == "fresh" {
			resetModelRouterABIState(t)
		}
		blocked = selectUpgradeFixture(t, path)
		if blocked.store != nil || blocked.upgrade == nil || blocked.upgrade.phase != "failed" || !errors.Is(blocked.upgrade.failure, errLegacyOwner) {
			t.Fatalf("%s did not refuse the unreleased peer", mode)
		}
		if legacyOwnerCheck(blocked.upgrade.failure) != "peer_not_released" {
			t.Fatal("unreleased peer misclassified", blocked.upgrade.failure)
		}
		route, err := blocked.RouteModel(t.Context(), pluginapi.ModelRouteRequest{RequestedModel: "available"})
		if err != nil || !route.Handled {
			t.Fatal("unsafe peer blocked routing", err)
		}
		if files, err := filepath.Glob(upgradeDirectory(path) + "*"); err != nil || len(files) != 0 {
			t.Fatal("refusal created upgrade evidence", err)
		}
		usageHandles.Lock()
		opened := len(usageHandles.m)
		usageHandles.Unlock()
		if opened != 0 || !os.SameFile(original, recoveryFixtureStat(t, path)) {
			t.Fatal("second engine opened or replaced current store")
		}
	}
	if err = peer.call(pluginabi.MethodPluginQuiesce, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if owners, _, err = storagePeers(); err != nil || len(owners) != 0 {
		t.Fatal("peer did not release storage", err)
	}
	if err = blocked.quiesce(); err != nil || ModelRouterStorageReleasedV1() != 1 {
		t.Fatal("blocked image did not attest release", err)
	}
	reloaded := registerUpgradeFixture(t, path)
	if reloaded.upgrade != nil || reloaded.store == nil || ModelRouterStorageReleasedV1() != 0 || recoveryFixtureInt(t, reloaded.store.db, "SELECT count(*) FROM requests") != 2 {
		t.Fatal("same-image reload did not recover the released store")
	}
	ModelRouterPluginShutdown()
	if ModelRouterStorageReleasedV1() != 1 {
		t.Fatal("clean shutdown did not release storage")
	}
	resetModelRouterABIState(t)
	restored := registerUpgradeFixture(t, path)
	if restored.store == nil || restored.upgrade != nil || recoveryFixtureInt(t, restored.store.db, "SELECT count(*) FROM requests") != 2 {
		t.Fatal("normal open after release failed")
	}
}
