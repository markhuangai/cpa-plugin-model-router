package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteLocalActivityOwnerIsScopedToItsRetainedPool(t *testing.T) {
	root := t.TempDir()
	pathA, pathB := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
	open := func(path string) *usageStore {
		t.Helper()
		store, err := openUsageStore(path, 30)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		})
		return store
	}
	writer, peer := open(pathA), open(pathA)
	if writer.db != peer.db {
		t.Fatal("fixture wrappers did not share A's original pool")
	}
	wall := time.Now().UTC()
	// B's real startup pass must retain both rows so the queries below test
	// filtering before the explicit later prune. The later clock also makes
	// any copied heartbeat stale without sleeping or racing A's heartbeat.
	now := wall.Add(24 * time.Hour)
	expired, recent := usageRetentionCutoff(now).Add(-time.Minute), wall.Add(-time.Minute)
	var active []*routeActivity
	finish := func() {
		t.Helper()
		for _, activity := range active {
			if err := activity.finish("fixture-complete", now); err != nil {
				t.Error(err)
			}
		}
		active = nil
	}
	t.Cleanup(finish)
	hold := func(id string, start time.Time) {
		t.Helper()
		activity, err := writer.beginActivity(id, "fixture-route", false, start)
		if err != nil {
			t.Fatal(err)
		}
		active = append(active, activity)
	}
	hold("held", expired)
	hold("held-recent", recent)
	ownerID := active[0].owner.id
	if active[0].owner != active[1].owner {
		t.Fatal("both synthetic routes must share A's admitted owner")
	}
	// The same-file wrapper's failed new owner admission must unwind without
	// losing the existing owner's protection or leaking an extra registry entry.
	if duplicate, err := peer.beginActivity("held", "fixture-route", false, expired); err == nil {
		active = append(active, duplicate)
		t.Fatal("expected duplicate activity admission to fail")
	}
	if got := retainedActivityOwnerJSON(peer.db); got != `["`+ownerID+`"]` {
		t.Fatal("failed admission changed the same-pool local owner set")
	}

	// SQLite takes a consistent snapshot from the still-open WAL store with
	// both routes admitted. Neither the live main file nor WAL is copied raw.
	recoveryFixtureExec(t, writer.db, "VACUUM main INTO ?", pathB)
	copyFile, err := usageFileIdentity(pathB)
	if err != nil {
		t.Fatal(err)
	}
	// The positive A control now depends only on its own local admission.
	// A late heartbeat UPDATE cannot recreate the deleted SQL row.
	recoveryFixtureExec(t, peer.db, "DELETE FROM route_activity_owners WHERE id=?", ownerID)
	other := open(pathB)
	if writer.db == other.db || os.SameFile(writer.current.Load().file, copyFile) || !os.SameFile(other.current.Load().file, copyFile) {
		t.Fatal("B must serve the distinct physical snapshot, not A or a replacement")
	}
	if got := recoveryFixtureInt(t, other.db, `SELECT COUNT(*) FROM route_activity WHERE owner_id=? AND finish_ns IS NULL
		AND ((id='held' AND start_ns=?) OR (id='held-recent' AND start_ns=?))`, ownerID, expired.UnixNano(), recent.UnixNano()); got != 2 {
		t.Fatalf("snapshot did not preserve both unfinished operations with A's owner ID: %d rows", got)
	}
	if got := recoveryFixtureInt(t, other.db, `SELECT COUNT(*) FROM route_activity_owners
		WHERE id=? AND heartbeat_ns>0 AND heartbeat_ns<?`, ownerID, now.Add(-activityLease).UnixNano()); got != 1 {
		t.Fatal("B must inherit a stale persisted heartbeat independent of A's live registration")
	}
	if err := writer.Reconfigure(pathB, 30); err != nil {
		t.Fatal(err)
	}
	if writer.db != other.db {
		t.Fatal("reconfigured wrapper did not adopt B's verified pool")
	}

	checkPage := func(store *usageStore, live bool, outcome string, ids ...string) {
		t.Helper()
		page, err := store.listActivity(live, 0, 10, now)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != len(ids) || len(page.Items) != len(ids) {
			t.Fatalf("live=%t count/page: got %#v, want %v", live, page, ids)
		}
		for i, id := range ids {
			if page.Items[i].ID != id || page.Items[i].Outcome != outcome {
				t.Fatalf("live=%t item %d: got %#v, want %q/%s", live, i, page.Items[i], id, outcome)
			}
		}
	}
	checkPage(peer, true, "live", "held-recent", "held")
	checkPage(peer, false, "")
	if d, err := peer.activityDetail("held", now); err != nil || d.Outcome != "live" {
		t.Fatalf("held route was not visible to another wrapper on its original pool: %#v, %v", d, err)
	}
	checkCopy := func() {
		t.Helper()
		// writer now reads B while its outstanding operations still retain A.
		checkPage(writer, true, "")
		checkPage(other, false, "unknown", "held-recent")
		if _, err := other.activityDetail("held", now); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("a copied owner exposed expired detail: %v", err)
		}
		if d, err := other.activityDetail("held-recent", now); err != nil || d.Outcome != "unknown" {
			t.Fatalf("a copied owner was treated as locally admitted: %#v, %v", d, err)
		}
	}
	checkCopy()
	// A stale durable row could still be another participant's stalled
	// lease, so model its retirement on B before testing physical pruning.
	recoveryFixtureExec(t, other.db, "DELETE FROM route_activity_owners WHERE id=?", ownerID)
	checkCopy()
	for _, store := range []*usageStore{peer, other} {
		if err := pruneUsageRetention(t.Context(), store.db, now, "fixture-owner-scope"); err != nil {
			t.Fatal(err)
		}
	}
	if recoveryFixtureInt(t, peer.db, "SELECT COUNT(*) FROM route_activity WHERE owner_id=? AND finish_ns IS NULL", ownerID) != 2 ||
		recoveryFixtureInt(t, other.db, "SELECT COUNT(*) FROM route_activity WHERE id='held'") != 0 ||
		recoveryFixtureInt(t, other.db, "SELECT COUNT(*) FROM route_activity WHERE id='held-recent' AND finish_ns IS NULL") != 1 {
		t.Fatal("prune did not distinguish A's admitted routes from B's abandoned snapshot")
	}
	if err := peer.ResetUsage(); err != nil {
		t.Fatal(err)
	}
	finish()
	if retainedActivityOwnerJSON(peer.db) != "[]" || retainedActivityOwnerJSON(writer.db) != "[]" {
		t.Fatal("clearing and reconfiguring left a local owner registration behind")
	}
	if recoveryFixtureInt(t, peer.db, "SELECT COUNT(*) FROM route_activity") != 0 ||
		recoveryFixtureInt(t, other.db, "SELECT COUNT(*) FROM route_activity WHERE id='held-recent' AND finish_ns IS NULL") != 1 {
		t.Fatal("late completion recreated an A route or changed its abandoned copy on B")
	}
}
