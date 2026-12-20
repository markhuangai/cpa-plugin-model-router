package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

var errStaleActivation = errors.New("migration selection is no longer current")

type upgradeSource struct {
	Path, Identity, LockID string
}

type upgradeCapture struct {
	Source            upgradeSource
	Attempt, Identity string
	File              recoveryFile
}

type upgradeSelection struct {
	Generation string
	Verified   recoveryFile
	Published  time.Time
}

func readUpgradeReceipt(path string, value any) error {
	before, err := privateImportID(path)
	if err != nil {
		return err
	}
	f, err := openLegacyReadOnly(path)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err == nil {
		var id string
		id, err = upgradeFileID(path, info)
		if id != before {
			err = errors.Join(errRecoveryIdentity, err)
		}
	}
	var raw []byte
	if err == nil {
		raw, err = io.ReadAll(io.LimitReader(f, 65537))
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if len(raw) > 65536 || json.Unmarshal(raw, value) != nil {
		return errRecoveryJournal
	}
	canonical, err := json.Marshal(value)
	if err != nil || !bytes.Equal(bytes.TrimSpace(raw), canonical) {
		return errRecoveryJournal
	}
	after, err := privateImportID(path)
	if err != nil || after != before {
		return errors.Join(errRecoveryIdentity, err)
	}
	return nil
}

func checkFailedCaptures(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "source.json" {
			continue
		}
		if !validRecoveryID(entry.Name()) || !entry.IsDir() {
			return errRecoveryIdentity
		}
		dir := filepath.Join(root, entry.Name())
		if err = privateRecoveryDir(dir); err != nil {
			return err
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, file := range files {
			switch file.Name() {
			case "snapshot.db", "snapshot.db-journal", "snapshot.db-wal", "snapshot.db-shm":
				if _, err = privateImportID(filepath.Join(dir, file.Name())); err != nil {
					return err
				}
			default:
				return errRecoveryIdentity
			}
		}
	}
	return nil
}

func (u *usageUpgrade) prepare(ctx context.Context, source upgradeSource, attempt int) (*usageImport, bool, error) {
	root := upgradeDirectory(source.Path)
	binding := filepath.Join(root, "source.json")
	if err := privateRecoveryDir(root); errors.Is(err, os.ErrNotExist) {
		if err = absentRecoveryFile(root + ".selected"); err != nil {
			return nil, false, err
		}
		if err = createRecoveryDirectory(root); err != nil {
			return nil, false, err
		}
		if err = syncParentDirectory(root); err != nil {
			return nil, false, err
		}
		if err = writeUpgradeReceipt(binding, source); err != nil {
			return nil, false, err
		}
	} else if err != nil {
		return nil, false, err
	}
	var bound upgradeSource
	if err := readUpgradeReceipt(binding, &bound); err != nil || bound != source {
		return nil, false, errors.Join(errUsageOwnerIdentity, err)
	}
	var capture upgradeCapture
	captured := filepath.Join(root, "captured.json")
	selected := root + ".selected"
	committed := filepath.Join(root, "activated.json")
	if absentRecoveryFile(captured) == nil {
		if err := absentRecoveryFile(selected); err != nil {
			return nil, false, err
		}
		if err := absentRecoveryFile(committed); err != nil {
			return nil, false, err
		}
		if err := checkFailedCaptures(root); err != nil {
			return nil, false, err
		}
		stageID := u.id
		if attempt > 1 {
			stageID = diagnosticOperationID()
		}
		snapshot, err := u.capture(ctx, stageID, attempt)
		if err != nil {
			return nil, false, err
		}
		capture = upgradeCapture{Source: source, Attempt: stageID}
		if capture.Identity, err = privateImportID(snapshot); err != nil {
			return nil, false, err
		}
		if capture.File, err = recoveryFingerprint(snapshot); err != nil || !capture.File.Present {
			return nil, false, errors.Join(errRecoveryIdentity, err)
		}
		if err = writeUpgradeReceipt(captured, capture); err != nil {
			return nil, false, err
		}
	}
	if err := readUpgradeReceipt(captured, &capture); err != nil || capture.Source != source || !validRecoveryID(capture.Attempt) || !capture.File.Present {
		return nil, false, errors.Join(errRecoveryIdentity, err)
	}
	snapshot := filepath.Join(root, capture.Attempt, "snapshot.db")
	if err := privateRecoveryDir(filepath.Dir(snapshot)); err != nil {
		return nil, false, err
	}
	if id, err := privateImportID(snapshot); err != nil || id != capture.Identity || id == source.Identity {
		return nil, false, errors.Join(errRecoveryIdentity, err)
	}
	if err := matchesRecoveryFile(snapshot, capture.File); err != nil {
		return nil, false, err
	}
	if absentRecoveryFile(selected) != nil {
		var selection upgradeSelection
		if err := readUpgradeReceipt(selected, &selection); err != nil || !validRecoveryID(selection.Generation) || !selection.Verified.Present || selection.Published.IsZero() {
			return nil, false, errors.Join(errRecoveryJournal, err)
		}
		dir := filepath.Join(root, selection.Generation)
		if err := privateRecoveryDir(dir); err != nil {
			return nil, false, err
		}
		verified := filepath.Join(dir, "verified.json")
		if err := matchesRecoveryFile(verified, selection.Verified); err != nil {
			return nil, false, err
		}
		var m usageImport
		if err := readUpgradeReceipt(verified, &m); err != nil {
			return nil, false, err
		}
		if m.ID != selection.Generation || m.Source != source.Path || m.SourceID != source.Identity || m.CaptureID != capture.Attempt ||
			m.SnapshotID != capture.Identity || m.Snapshot != capture.File || m.Destination != source.Path+"."+m.Reference.UTC().Format("20060102")+"."+m.ID+".db" ||
			m.Checked.Before(m.Reference) || m.Checked.After(selection.Published) || !m.Sealed.Present || m.DestinationID == m.SourceID || m.DestinationID == m.SnapshotID {
			return nil, false, errRecoveryIdentity
		}
		if err := m.checkFiles(); err != nil {
			return nil, false, err
		}
		if absentRecoveryFile(committed) == nil {
			if err := matchesRecoveryFile(m.Destination, m.Sealed); err != nil {
				return nil, false, err
			}
			if err := syncParentDirectory(selected); err != nil {
				return nil, false, err
			}
			if err := writeUpgradeReceipt(committed, selection); err != nil {
				return nil, false, err
			}
		}
		var active upgradeSelection
		if err := readUpgradeReceipt(committed, &active); err != nil || active != selection {
			return nil, false, errors.Join(errRecoveryJournal, err)
		}
		u.mu.Lock()
		u.generation = m.ID
		u.mu.Unlock()
		return &m, true, nil
	}
	if err := absentRecoveryFile(committed); err != nil {
		return nil, false, err
	}
	u.mu.Lock()
	if !u.stopped {
		u.phase = "copy"
	}
	u.mu.Unlock()
	u.log("captured", "captured", nil)
	m, err := u.buildImport(ctx, snapshot, time.Now().UTC(), u.generation, attempt)
	if err != nil {
		return nil, false, err
	}
	if m.Snapshot != capture.File || m.SnapshotID != capture.Identity || m.SourceID != source.Identity {
		return nil, false, errRecoveryIdentity
	}
	return m, false, nil
}

// Every updated image takes this exclusive lock before touching B and keeps it through the last SQLite close.
func (u *usageUpgrade) resume(ctx context.Context, attempt int) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if u.admissionErr != nil {
		return u.admissionErr
	}
	source, err := canonicalUsagePathMode(u.source, false)
	if err != nil {
		return err
	}
	if err = verifySnapshotIdentity(source, u.original); err != nil {
		return err
	}
	id, err := upgradeFileID(source, u.original)
	if err != nil {
		return err
	}
	root := upgradeDirectory(source)
	// An unreleased updated peer is not evidence of legacy storage.
	if _, statErr := os.Lstat(root); errors.Is(statErr, os.ErrNotExist) {
		image, ownerErr := residentLegacyImage()
		if ownerErr != nil {
			return ownerErr
		}
		if ownerErr = image.verify(); ownerErr != nil {
			return ownerErr
		}
	} else if statErr != nil {
		return statErr
	} else if err = privateRecoveryDir(root); err != nil {
		return err
	}
	guard, err := acquireStorageSidecar(root+".lock", false, 0, nil)
	if err != nil {
		if errors.Is(err, errUsageOwnerBusy) && !errors.Is(err, errUsageOwnerClose) {
			return errUsageOwnerBusy
		}
		return err
	}
	defer func() {
		if guard != nil && !errors.Is(result, errUsageOwnerClose) && !errors.Is(result, errLegacyCleanup) {
			if closeErr := guard.Close(); closeErr != nil {
				result = errors.Join(result, errUsageOwnerClose, closeErr)
			}
		}
	}()
	lockInfo, err := guard.file.Stat()
	if err != nil {
		return err
	}
	lockID, err := upgradeFileID(root+".lock", lockInfo)
	if err != nil {
		return err
	}
	m, selected, err := u.prepare(ctx, upgradeSource{source, id, lockID}, attempt)
	if err != nil {
		return err
	}
	if err = m.checkFiles(); err != nil {
		return err
	}
	if err = rejectSQLiteMigrationArtifacts(m.Destination); err != nil {
		return err
	}
	for _, name := range []string{recoveryMarkerName(m.Destination), m.Destination + offlineRecoverySuffix} {
		if err = absentRecoveryFile(name); err != nil {
			return err
		}
	}
	if current, e := privateImportID(root + ".lock"); e != nil || current != lockID {
		return errors.Join(errUsageOwnerIdentity, e)
	}
	if !selected {
		if err = matchesRecoveryFile(m.Destination, m.Sealed); err != nil {
			return err
		}
		verified, err := recoveryFingerprint(filepath.Join(m.directory(), "verified.json"))
		if err != nil || !verified.Present {
			return errors.Join(errRecoveryIdentity, err)
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		u.mu.Lock()
		if u.stopped {
			u.mu.Unlock()
			return context.Canceled
		}
		u.phase = "activation"
		selection := upgradeSelection{m.ID, verified, time.Now().UTC()}
		if selection.Published.Before(m.Checked) {
			err = errRecoveryIdentity
		} else {
			err = writeUpgradeReceipt(root+".selected", selection)
		}
		u.mu.Unlock()
		if err != nil {
			return err
		}
		u.log("activation", "published", nil)
		if err = writeUpgradeReceipt(filepath.Join(root, "activated.json"), selection); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = m.checkFiles(); err != nil {
		return err
	}
	if err = syncParentDirectory(filepath.Join(root, "activated.json")); err != nil {
		return err
	}
	store, err := openUsageStore(m.Destination, defaultRetentionDays)
	if err != nil {
		return err
	}
	h := store.current.Load()
	h.upgradeGuard = guard
	guard = nil
	defer func() {
		if result != nil {
			result = errors.Join(result, store.Close())
		}
	}()
	if h.path != m.Destination {
		return errRecoveryIdentity
	}
	if err = h.verifyIdentity(); err != nil {
		return err
	}
	if err = m.checkFiles(); err != nil {
		return err
	}
	if err = pruneUsageRetention(ctx, store.db, time.Now().UTC(), m.ID); err != nil {
		return err
	}
	return u.activate(ctx, m, store)
}

func (u *usageUpgrade) activate(ctx context.Context, m *usageImport, store *usageStore) error {
	// Registration can cancel and join us while holding this mutex.
	for !modelRouterRegistration.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	defer modelRouterRegistration.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	modelRouterABIState.Lock()
	defer modelRouterABIState.Unlock()
	p := modelRouterABIState.plugin
	if err := ctx.Err(); err != nil {
		return err
	}
	if u.stopped || p == nil || p.upgrade != u || p.quiesced.Load() || modelRouterABIState.shuttingDown || p.config.DataPath != u.source {
		return errStaleActivation
	}
	fresh := p.withResumedTracking(store, time.Now().UTC())
	fresh.generation = m
	u.phase, u.snapshot, u.verified = "ready", m.snapshot(), m
	modelRouterABIState.plugin = fresh
	return nil
}
