package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type usageUpgrade struct {
	verified                                *usageImport
	failure                                 error
	attempt                                 int
	gap                                     *usageGap
	mu                                      sync.Mutex
	id, source, phase, snapshot, generation string
	cancel                                  context.CancelFunc
	done                                    chan struct{}
	cold, stopped, repeatReported           bool
	original                                os.FileInfo
	admissionErr                            error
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
	image, err := residentLegacyImage()
	if err == nil || image.peers != 0 || err != errLegacyOwner {
		if evidence == nil && (err == nil || image.peers > 1) && allStorageReleased(image) {
			if _, identityErr := usageFileIdentity(path); identityErr == nil {
				return nil, nil
			}
		}
		// Verify a possible single legacy owner only after CPA selects this candidate.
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
	id := diagnosticOperationID()
	return &usageUpgrade{id: id, generation: id, gap: newUsageGap(id), source: path, phase: "pending", original: original, admissionErr: err}
}

func (u *usageUpgrade) log(phase, outcome string, err error) {
	u.mu.Lock()
	generation, attempt := u.generation, max(1, u.attempt)
	verified := u.verified
	u.mu.Unlock()
	ready := phase == "ready"
	fields := map[string]any{"operation_id": u.id, "store_generation": generation, "phase": phase, "outcome": outcome, "attempt": attempt, "elapsed_ms": time.Since(u.gap.started).Milliseconds(), "deadline": u.gap.started.Add(10 * time.Minute)}
	if verified != nil {
		for k, v := range verified.counts() {
			fields[k] = v
		}
		fields["source_generation"] = verified.CaptureID
		fields["destination_generation"] = verified.ID
	}
	fields["tracking"], fields["editable"] = ready, ready
	for k, v := range u.gap.counts() {
		fields[k] = v
	}
	level := "info"
	if err != nil {
		level = "error"
		for k, v := range recoveryCause(err) {
			fields[k] = v
		}
		if errors.Is(err, errLegacyOwner) {
			fields["cause"] = "unverified_legacy_owner"
		}
		if errors.Is(err, errUsageOwnerIdentity) {
			fields["cause"] = "snapshot_identity_changed"
		}
		if errors.Is(err, errStaleActivation) {
			fields["cause"] = "stale_activation"
		}
		if errors.Is(err, errUsageOwnerBusy) {
			fields["cause"] = "contention"
		}
		if phase == "retry" {
			level = "warn"
			fields["next_action"] = "retry_after_contention"
		}
	}
	logModelRouterEvent("", level, "model_router.storage.migration", fields)
}

func (u *usageUpgrade) start() {
	if u == nil {
		return
	}
	u.mu.Lock()
	if u.stopped || u.done != nil {
		report := !u.stopped && !u.repeatReported
		u.repeatReported = true
		u.mu.Unlock()
		if report {
			u.log("selection", "already_started", nil)
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	u.cancel, u.done, u.phase = cancel, make(chan struct{}), "snapshot"
	go u.run(ctx)
	u.mu.Unlock()
}

func (u *usageUpgrade) run(ctx context.Context) {
	defer close(u.done)
	defer u.cancel()
	u.log("pause", "started", nil)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		u.mu.Lock()
		u.attempt = attempt
		if attempt > 1 {
			u.generation = diagnosticOperationID()
		}
		u.mu.Unlock()
		err = u.resume(ctx, attempt)
		if err == nil {
			u.log("ready", "resumed", nil)
			return
		}
		if attempt == 3 || !retryableUpgrade(err) {
			break
		}
		u.log("retry", "waiting", err)
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(time.Duration(attempt) * 150 * time.Millisecond):
			continue
		}
		break
	}
	u.mu.Lock()
	if u.stopped || errors.Is(ctx.Err(), context.Canceled) {
		u.mu.Unlock()
		u.log("cancel", "cancelled", nil)
		return
	}
	u.phase, u.failure = "failed", err
	u.mu.Unlock()
	u.log("failed", "failed", err)
}

func retryableUpgrade(err error) bool {
	if errors.Is(err, errUsageOwnerClose) || errors.Is(err, errLegacyCleanup) || errors.Is(err, context.Canceled) {
		return false
	}
	return errors.Is(err, errUsageOwnerBusy) || retentionTransient(err)
}

func (u *usageUpgrade) capture(ctx context.Context, stageID string, attempt int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	source, err := canonicalUsagePathMode(u.source, false)
	if err != nil {
		return "", err
	}
	if u.admissionErr != nil {
		return "", u.admissionErr
	}
	if err = verifySnapshotIdentity(source, u.original); err != nil {
		return "", err
	}
	if err = checkImportCapacity(source, 4); err != nil {
		return "", err
	}
	root := upgradeDirectory(source)
	stage := filepath.Join(root, stageID)
	if err = createRecoveryDirectory(stage); err != nil {
		return "", err
	}
	if err = syncParentDirectory(stage); err != nil {
		return "", err
	}
	snapshot, err := (snapshotCopyOptions{cold: u.cold, attempt: attempt, generation: u.generation}).capture(ctx, source, stage, u.id)
	if err != nil {
		return "", err
	}
	if err = verifySnapshotIdentity(source, u.original); err != nil {
		return "", err
	}
	return snapshot, nil
}

func (u *usageUpgrade) stop() {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.stopped = true
	u.phase = "stopped"
	u.snapshot = ""
	u.verified = nil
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
	if p.store != nil {
		if err := p.store.drain(); err != nil {
			return err
		}
	}
	if !noUsageHandles() {
		return errUsageOwnerBusy
	}
	storageReleased.Store(true)
	if p.generation != nil {
		fields := p.gap.counts()
		fields["operation_id"], fields["store_generation"] = p.gap.id, p.generation.ID
		fields["phase"], fields["outcome"] = "quiesce", "released"
		fields["tracking"], fields["editable"] = false, false
		logModelRouterEvent("", "info", "model_router.storage.migration", fields)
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
