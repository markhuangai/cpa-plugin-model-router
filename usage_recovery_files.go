package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type recoveryFile struct {
	Present bool
	Size    int64
	SHA256  string
}

func recoveryMarkerName(path string) string     { return path + ".recovery-v1.json" }
func recoveryPrivateDir(path, id string) string { return path + ".recovery-" + id }
func validRecoveryID(s string) bool {
	if len(s) < 20 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= '2' && r <= '7') {
			return false
		}
	}
	return true
}
func regularRecoveryFile(path string) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errRecoveryIdentity
	}
	return fi, nil
}

// Require every name by which we believe the closed inode is reachable.
// Neither equal bytes nor two matching names prove there isn't a third
// hard link. Use native metadata, not Windows' Unix emulation/mode bits.
func requireRecoveryLinks(names ...string) (os.FileInfo, error) {
	var first os.FileInfo
	for _, name := range names {
		info, links, err := probeUsageFileMetadata(name)
		if err != nil {
			return nil, errors.Join(errRecoveryIdentity, err)
		}
		if links != uint64(len(names)) || first != nil && !os.SameFile(first, info) {
			return nil, errRecoveryIdentity
		}
		if first == nil {
			first = info
		}
	}
	return first, nil
}
func confirmedRecoveryLinks(names ...string) error {
	_, err := requireRecoveryLinks(names...)
	return err
}

func recoveryFingerprint(path string) (recoveryFile, error) {
	fi, err := regularRecoveryFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return recoveryFile{}, nil
	}
	if err != nil {
		return recoveryFile{}, err
	}
	h, err := sha256File(path)
	if err != nil {
		return recoveryFile{}, err
	}
	after, err := regularRecoveryFile(path)
	if err != nil {
		return recoveryFile{}, err
	}
	if !os.SameFile(fi, after) || fi.Size() != after.Size() || !fi.ModTime().Equal(after.ModTime()) {
		return recoveryFile{}, errRecoveryIdentity
	}
	return recoveryFile{true, fi.Size(), h}, nil
}
func matchesRecoveryFile(path string, want recoveryFile) error {
	got, err := recoveryFingerprint(path)
	if err != nil {
		return err
	}
	if got != want {
		return errRecoveryIdentity
	}
	return nil
}
func absentRecoveryFile(path string) error {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errRecoveryIdentity
}
func privateRecoveryDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return errRecoveryIdentity
	}
	return verifyRecoveryPrivateAccess(path, true)
}

// Metadata-only inspection: reject an alias to another DB or operator file
// under one of SQLite's sidecar names without opening it for write.
func recoverySidecarEntries(path string) ([2]os.FileInfo, error) {
	var entries [2]os.FileInfo
	for i, suffix := range []string{"-wal", "-shm"} {
		fi, err := usageFileIdentity(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return entries, err
		}
		entries[i] = fi
	}
	return entries, nil
}

// An unresolved rollback journal or a lone SHM may belong to another set.
func sqliteAdmissionSidecars(path string) ([2]os.FileInfo, error) {
	if err := absentRecoveryFile(path + "-journal"); err != nil {
		return [2]os.FileInfo{}, err
	}
	entries, err := recoverySidecarEntries(path)
	if err == nil && entries[0] == nil && entries[1] != nil {
		return entries, errRecoveryIdentity
	}
	return entries, err
}

// Only the dedicated bbolt protocol may use its migration artifacts.
func rejectSQLiteMigrationArtifacts(path string) error {
	for _, suffix := range []string{".migration-v1.json", ".migration-v1.json.tmp", ".sqlite-v1.migrating"} {
		if err := absentRecoveryFile(path + suffix); err != nil {
			return err
		}
	}
	return nil
}

// A missing primary next to any prior recovery set is never a first install.
func rejectRecoverySidecars(path string) error {
	if _, err := sqliteAdmissionSidecars(path); err != nil {
		return err
	}
	// Missing main plus a verified quarantine means prior use. A case or
	// normalization variant may designate the same archive on this volume.
	// Use identity, not case folding, so genuinely distinct files still work.
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	for _, e := range entries {
		const marker = ".recovery-"
		at := strings.LastIndex(e.Name(), marker)
		if at <= 0 {
			continue
		}
		id := e.Name()[at+len(marker):]
		if !validRecoveryID(id) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		requested := recoveryPrivateDir(path, id)
		if p != requested {
			fi, err := os.Lstat(requested)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			actual, err := e.Info()
			if err != nil {
				return err
			}
			if !os.SameFile(fi, actual) {
				continue
			}
		}
		return errRecoveryIdentity
	}
	return nil
}

const offlineRecoverySuffix = ".offline-recovery.json"

func rejectOfflineArtifacts(path string) error {
	return errors.Join(absentRecoveryFile(recoveryMarkerName(path)), absentRecoveryFile(path+offlineRecoverySuffix))
}

func removeSynced(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncParentDirectory(path)
}

func requireBareRecoveryMain(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := absentRecoveryFile(path + suffix); err != nil {
			return err
		}
	}
	return nil
}
