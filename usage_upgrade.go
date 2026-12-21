package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
)

type usageUpgrade struct {
	mu                    sync.Mutex
	id, source, phase     string
	verified              *usageImport
	failure, admissionErr error
	cancel                context.CancelFunc
	done                  chan struct{}
	stopped, startedFresh bool
	rootOccupied          bool
	original              os.FileInfo
	sourceErr             error
	copied, skipped       int64
}

func upgradeDirectory(path string) string { return path + ".router-upgrade-v1" }

// A process restart can remove every resident peer while leaving an unfinished attempt on disk.
func resolveUsageUpgrade(path string) (*usageUpgrade, error) {
	root := upgradeDirectory(path)
	var evidence error
	for _, name := range []string{root, root + ".selected", root + ".lock"} {
		evidence = absentRecoveryFile(name)
		if errors.Is(evidence, errRecoveryIdentity) {
			return newUsageUpgrade(path), nil
		}
		if evidence != nil {
			break
		}
	}
	owners, peers, err := storagePeers()
	if err != nil || peers != 0 {
		if evidence == nil && err == nil && len(owners) == 0 {
			if _, identityErr := usageFileIdentity(path); identityErr == nil {
				return nil, nil
			}
		}
		// Verify legacy images only after CPA selects this candidate.
		u := newUsageUpgrade(path)
		if err != nil || evidence != nil {
			u.admissionErr = errors.Join(u.admissionErr, errLegacyOwner, err, evidence)
		}
		return u, nil
	}
	if evidence != nil {
		return nil, newStorageOpenFailure(diagnosticOperationID(), "inspect_upgrade_directory", evidence)
	}
	if _, err = os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if absentRecoveryFile(path+suffix) != nil {
				return newUsageUpgrade(path), nil
			}
		}
	}
	return nil, nil
}

func newUsageUpgrade(path string) *usageUpgrade {
	original, err := usageFileIdentity(path)
	return &usageUpgrade{id: diagnosticOperationID(), source: path, original: original, sourceErr: err, phase: "pending"}
}

func (u *usageUpgrade) log(phase, outcome string, err error) {
	u.mu.Lock()
	generation := u.id
	if u.verified != nil {
		generation = u.verified.ID
	}
	active := u.verified != nil && !u.stopped
	fields := map[string]any{"operation_id": u.id, "store_generation": generation, "phase": phase, "outcome": outcome, "tracking": active, "editable": active, "copied": u.copied}
	if u.verified != nil {
		fields["skipped"] = u.skipped
	}
	u.mu.Unlock()
	level := "info"
	if err != nil && outcome == "isolated" {
		fields["owner_check"] = legacyOwnerCheck(err)
	} else if err != nil {
		level = "error"
		for k, v := range recoveryCause(err) {
			fields[k] = v
		}
		fields["next_action"] = "fix_storage_and_reload"
		if errors.Is(err, errStaleActivation) {
			fields["cause"] = "stale_activation"
		}
		if errors.Is(err, errReaderStart) {
			fields["cause"], fields["next_action"] = "reader_start_failed", "check_private_temp_execution_and_reload"
		} else if errors.Is(err, errReaderStream) {
			fields["cause"], fields["next_action"] = "reader_interrupted", "check_reader_process_and_reload"
		} else if errors.Is(err, errLegacyJournal) {
			fields["cause"] = "unsupported_legacy_journal"
		} else if errors.Is(err, errLegacyOwner) {
			fields["cause"] = "unverified_legacy_owner"
			fields["owner_check"] = legacyOwnerCheck(err)
		}
	} else if outcome == "partial" || outcome == "started_fresh" {
		level = "warn"
	}
	logModelRouterEvent("", level, "model_router.storage.migration", fields)
}

// Report the failed check without disclosing library paths or hashes.
func legacyOwnerCheck(err error) string {
	switch {
	case errors.Is(err, errLegacyPeer):
		return "peer_not_released"
	case errors.Is(err, errLegacyPath):
		if errors.Is(err, os.ErrNotExist) {
			return "shadow_missing"
		}
		return "shadow_unavailable"
	case errors.Is(err, errLegacyMapping):
		return "mapping_mismatch"
	case errors.Is(err, errLegacyDigest):
		return "digest_mismatch"
	case errors.Is(err, errLegacySymbols):
		return "symbol_origin"
	case errors.Is(err, errLegacyBuild):
		return "sqlite_build"
	case errors.Is(err, errLegacyThread):
		return "sqlite_thread_mode"
	case errors.Is(err, errLegacyVFS):
		return "sqlite_vfs"
	default:
		return "owner_unverified"
	}
}

func (u *usageUpgrade) start() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stopped || u.done != nil {
		return
	}
	u.startLocked(false)
}

func canIsolateOwner(err error) bool {
	return len(readerBinary) != 0 && errors.Is(err, errLegacyOwner) &&
		!errors.Is(err, errLegacyPeer) && !errors.Is(err, errLegacyJournal) && !errors.Is(err, errLegacyCleanup)
}

// A selection can already be durable when the reader fails during cleanup,
// before activation sets verified. Only a reload can reuse that selection.
func (u *usageUpgrade) markRootOccupied() {
	u.mu.Lock()
	u.rootOccupied = true
	u.mu.Unlock()
}

func (u *usageUpgrade) canRecoverLocked() bool {
	if u.stopped || u.rootOccupied || u.verified != nil || u.phase != "failed" || u.sourceErr != nil || len(readerBinary) == 0 {
		return false
	}
	select {
	case <-u.done:
		return canIsolateOwner(u.failure) || errors.Is(u.failure, errLegacySourceBusy) ||
			errors.Is(u.failure, errReaderStart) || errors.Is(u.failure, errReaderStream)
	default:
		return false
	}
}

func (p *modelRouterPlugin) startUsageRecovery(id string) bool {
	u := p.upgrade
	if u == nil || id != u.id {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	modelRouterABIState.Lock()
	defer modelRouterABIState.Unlock()
	if modelRouterABIState.plugin != p || modelRouterABIState.shuttingDown || p.quiesced.Load() || !u.canRecoverLocked() {
		return false
	}
	u.startLocked(true)
	return true
}

func (u *usageUpgrade) startLocked(settingsOnly bool) {
	ctx, cancel := context.WithCancel(context.Background())
	u.cancel, u.done, u.phase, u.failure = cancel, make(chan struct{}), "settings", nil
	if settingsOnly {
		u.phase = "recovering"
	}
	go u.run(ctx, settingsOnly)
}

func (u *usageUpgrade) run(ctx context.Context, settingsOnly bool) {
	defer close(u.done)
	defer u.cancel()
	phase := "pause"
	if settingsOnly {
		phase = "recovery"
	}
	u.log(phase, "started", nil)
	err := u.resume(ctx, settingsOnly)
	if err == nil {
		return
	}
	u.mu.Lock()
	if u.stopped || ctx.Err() != nil {
		u.mu.Unlock()
		u.log("cancel", "cancelled", nil)
		return
	}
	phase = "failed"
	if settingsOnly {
		phase = "recovery_failed"
	}
	u.phase, u.failure = phase, err
	u.mu.Unlock()
	u.log(phase, "failed", err)
}

func (u *usageUpgrade) stop() {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.stopped = true
	u.phase = "stopped"
	if u.cancel != nil {
		u.cancel()
	}
	done := u.done
	u.mu.Unlock()
	if done != nil {
		<-done
	}
}

// A resident image can outlive a rejected registration or a completed shutdown.
var storageReleased atomic.Bool

func init() { storageReleased.Store(true) }

func noUsageHandles() bool {
	usageHandles.Lock()
	defer usageHandles.Unlock()
	return len(usageHandles.m) == 0
}

func (p *modelRouterPlugin) quiesce() error {
	modelRouterRegistration.Lock()
	defer modelRouterRegistration.Unlock()
	modelRouterABIState.Lock()
	current := modelRouterABIState.plugin == p && !modelRouterABIState.shuttingDown
	modelRouterABIState.Unlock()
	if !current {
		return errUsageOwnerClose
	}
	p.quiesced.Store(true)
	p.upgrade.stop()
	p.history.stop()
	if p.store != nil {
		if err := p.store.drain(); err != nil {
			return err
		}
	}
	if !noUsageHandles() {
		return errUsageOwnerBusy
	}
	storageReleased.Store(true)
	if p.history != nil {
		p.history.log("quiesce", "released", nil)
	}
	return nil
}

// A quiescing image never holds up inference behind the management drain.
func (store *usageStore) admit() bool {
	if !store.admissions.TryRLock() {
		return false
	}
	if store.drained.Load() {
		store.admissions.RUnlock()
		return false
	}
	return true
}

func (store *usageStore) drain() error {
	store.drained.Store(true)
	store.admissions.Lock()
	defer store.admissions.Unlock()
	store.mu.Lock()
	owners := store.activityOwners
	store.activityOwners = nil
	store.mu.Unlock()
	var err error
	for _, owner := range owners {
		close(owner.stop)
		err = errors.Join(err, owner.releaseStorage())
	}
	return errors.Join(err, store.Close())
}
