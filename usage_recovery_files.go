package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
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
type recoveryManifest struct {
	Version           int
	ID, Phase, Stage  string
	Cutoff            int64
	Damaged           bool
	IsolatedCopy      bool `json:"isolated_copy,omitempty"`
	Original          [3]recoveryFile
	Sealed, Installed recoveryFile
	Expected          recoveryExpected
	Loss              recoveryLoss
	// Receipt only: expected originals observed missing when resuming an
	// already verified phase. It does not attribute their disappearance.
	MissingOriginals []string `json:"missing_originals,omitempty"`
}

var recoverySuffixes = [3]string{"", "-wal", "-shm"}
var recoveryOriginalNames = [3]string{"main", "wal", "shm"}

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

func resetRecoveryStage(stage string) (ret error) {
	identity, err := requireRecoveryLinks(stage, stage+".id")
	if err != nil {
		return err
	}
	// Never pass O_TRUNC: first prove this *opened* file is still the
	// protected stage, not whatever is now at an earlier-checked path.
	f, err := os.OpenFile(stage, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() { ret = errors.Join(ret, f.Close()) }()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	checked, err := requireRecoveryLinks(stage, stage+".id")
	if err != nil {
		return err
	}
	if !os.SameFile(identity, opened) || !os.SameFile(checked, opened) {
		return errRecoveryIdentity
	}
	if err = f.Truncate(0); err != nil {
		return err
	}
	return f.Sync()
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
func sameRecoveryFile(a, b string) (bool, error) {
	i, err := regularRecoveryFile(a)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	j, err := regularRecoveryFile(b)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(i, j), nil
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

// Validate every private entry before moving or deleting anything. A file
// with an unknown name, unknown ACL or non-regular identity is never ignored.
func checkRecoveryDirectoryContents(dir string, allowed map[string]bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !allowed[name] {
			return errRecoveryIdentity
		}
		path := filepath.Join(dir, name)
		if _, err = regularRecoveryFile(path); err != nil {
			return err
		}
		if err = verifyRecoveryPrivateAccess(path, false); err != nil {
			return err
		}
	}
	return nil
}

func decodeRecoveryFile(path string) (*recoveryManifest, error) {
	fi, err := regularRecoveryFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	current, err := requireRecoveryLinks(path)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(fi, current) {
		return nil, errRecoveryIdentity
	}
	if fi.Size() > 65536 || runtime.GOOS != "windows" && fi.Mode().Perm()&0077 != 0 {
		return nil, errRecoveryIdentity
	}
	if err = verifyRecoveryPrivateAccess(path, false); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(fi, opened) {
		return nil, errors.Join(errRecoveryIdentity, err)
	}
	raw, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return nil, err
	}
	if len(raw) > 65536 {
		return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
	}
	var m recoveryManifest
	if err = json.Unmarshal(raw, &m); err != nil {
		return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
	}
	// The journal/receipt is generated by us, not a user-authored JSON
	// object. Exactly the canonical typed wire shape (whitespace aside)
	// proves the writer actually supplied its bools, digests and complete
	// fixed-length inventories. Struct decoding alone loses omissions,
	// nulls, duplicate members, case aliases, and array padding/truncation.
	canonical, err := json.Marshal(&m)
	if err != nil {
		return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
	}
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil || !bytes.Equal(compact.Bytes(), canonical) {
		return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
	}
	if m.Version != 1 || !validRecoveryID(m.ID) || !m.Original[0].Present || m.Original[0].Size == 0 ||
		m.Original[2].Present && !m.Original[1].Present || m.Cutoff == 0 || m.Stage != "" && !validRecoveryID(m.Stage) {
		return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
	}
	switch m.Phase {
	case "copying":
		if m.Sealed.Present || m.Installed.Present || m.Expected.State != "" || m.Expected.Tables != nil {
			return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
		}
	case "ready", "installed", "verified":
		if m.Stage == "" || !m.Sealed.Present || m.Sealed.Size == 0 || !validOfflineSHA(m.Expected.State) || m.Expected.Sequence < 0 ||
			m.Expected.Tables == nil || m.Loss.Invalid == nil || m.Loss.Expired == nil ||
			m.Loss.Orphans == nil || m.Loss.Duplicates == nil || m.Loss.Unknown == nil {
			return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
		}
		// Installed bytes may differ from sealed bytes after SQLite's
		// verified DELETE-to-WAL header change; verify each own witness.
		if m.Phase == "verified" && (!m.Installed.Present || m.Installed.Size == 0) ||
			m.Phase != "verified" && m.Installed.Present {
			return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
		}
	default:
		return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
	}
	for _, fi := range append(m.Original[:], m.Sealed, m.Installed) {
		if fi.Size < 0 || fi.Present && !validOfflineSHA(fi.SHA256) || !fi.Present && (fi.Size != 0 || fi.SHA256 != "") {
			return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
		}
	}
	nextIndex := 0
	for _, name := range m.Loss.MissingIndexes {
		for nextIndex < len(recoveryIndexes) && recoveryIndexes[nextIndex].name != name {
			nextIndex++
		}
		if m.Phase == "copying" || nextIndex == len(recoveryIndexes) {
			return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
		}
		nextIndex++
	}
	// These names are observations, not authority. Receipts use the same
	// generated wire shape and preserve the original expected inventory.
	next := 0
	for _, name := range m.MissingOriginals {
		for next < len(recoveryOriginalNames) && recoveryOriginalNames[next] != name {
			next++
		}
		if m.Phase != "verified" || m.Damaged || next == len(recoveryOriginalNames) || !m.Original[next].Present {
			return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
		}
		next++
	}
	// A resume with contradictory loss/cleanup authority is not safe
	// justification for discarding the original set.
	if !m.Damaged && m.Loss.hasDamage() {
		return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
	}
	return &m, nil
}
func readRecoveryMarker(path string) (*recoveryManifest, error) {
	m, err := decodeRecoveryFile(recoveryMarkerName(path))
	if m != nil && len(m.MissingOriginals) != 0 {
		return nil, errors.Join(errRecoveryIdentity, errRecoveryJournal)
	}
	return m, err
}
func writeRecoveryJSON(path string, m *recoveryManifest, create bool) error {
	if !create {
		old, err := decodeRecoveryFile(path)
		if err != nil {
			return err
		}
		if old == nil || old.ID != m.ID {
			return errRecoveryIdentity
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".router-marker-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = restrictNewRecoveryMarker(tmp); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = verifyRecoveryPrivateAccess(tmp, false); err != nil {
		return errors.Join(err, f.Close())
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if create {
		if err = os.Link(tmp, path); err == nil {
			// Publish a single-name marker before its durable directory sync.
			// Losing this transition cannot justify following any unknown alias.
			err = os.Remove(tmp)
		}
	} else {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return err
	}
	return syncParentDirectory(path)
}
func checkQuarantineReceipt(path string, m *recoveryManifest) (bool, error) {
	old, err := decodeRecoveryFile(path)
	if err != nil {
		return false, err
	}
	if old == nil {
		return false, nil
	}
	a, _ := json.Marshal(old)
	b, _ := json.Marshal(m)
	if !bytes.Equal(a, b) {
		return false, errRecoveryIdentity
	}
	return true, nil
}
func ensureQuarantineReadOnly(path string, m *recoveryManifest) error {
	_, err := checkQuarantineReceipt(path, m)
	return err
}
func ensureQuarantine(path string, m *recoveryManifest) error {
	found, err := checkQuarantineReceipt(path, m)
	if err != nil || found {
		return err
	}
	return writeRecoveryJSON(path, m, true)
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

func rejectRecoverySidecars(path string) error {
	_, err := inspectRecoverySidecars(path)
	return err
}

// A finished restricted receipt is evidence of earlier use, not permission
// to restore the archived file set as the current primary.
func inspectRecoverySidecars(path string) (bool, error) {
	if _, err := sqliteAdmissionSidecars(path); err != nil {
		return false, err
	}
	// Missing main plus a verified quarantine means prior use. A case or
	// normalization variant may designate the same archive on this volume.
	// Use identity, not case folding, so genuinely distinct files still work.
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	priorUse := false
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
				return false, err
			}
			actual, err := e.Info()
			if err != nil {
				return false, err
			}
			if !os.SameFile(fi, actual) {
				continue
			}
		}
		if err = privateRecoveryDir(p); err != nil {
			return false, err
		}
		q, err := decodeRecoveryFile(filepath.Join(p, "verified.json"))
		if err != nil {
			return false, err
		}
		if q == nil || q.ID != id || q.Phase != "verified" {
			return false, errRecoveryIdentity
		}
		priorUse = true
	}
	return priorUse, nil
}

// Used only underneath the stable native path lock to recognize the two
// no-clobber hard links the durable transaction may itself leave at a crash.
func isManagedRecoveryAlias(path string, fi os.FileInfo) bool {
	m, err := readRecoveryMarker(path)
	if err != nil || m == nil || fi == nil {
		return false
	}
	d := recoveryPrivateDir(path, m.ID)
	if privateRecoveryDir(d) != nil {
		return false
	}
	var names []string
	switch m.Phase {
	case "ready":
		names = []string{"original", "stage-" + m.Stage}
	case "installed", "verified":
		names = []string{"stage-" + m.Stage}
	default:
		return false
	}
	for _, n := range names {
		target, err := regularRecoveryFile(filepath.Join(d, n))
		if err == nil && os.SameFile(fi, target) && verifyRecoveryPrivateAccess(filepath.Join(d, n), false) == nil {
			return confirmedRecoveryLinks(path, filepath.Join(d, n)) == nil
		}
	}
	return false
}
func newRecoveryStage(dir string) (string, error) {
	id := rand.Text()
	p := filepath.Join(dir, "stage-"+id)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return "", err
	}
	if err = verifyRecoveryPrivateAccess(p, false); err != nil {
		return "", err
	}
	if err = confirmedRecoveryLinks(p); err != nil {
		return "", err
	}
	if err = os.Link(p, p+".id"); err != nil {
		return "", err
	}
	if err = confirmedRecoveryLinks(p, p+".id"); err != nil {
		return "", err
	}
	return id, syncParentDirectory(p)
}
func removeSynced(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncParentDirectory(path)
}
func installSynced(from, to string) error {
	if err := os.Link(from, to); err != nil {
		return err
	}
	return syncParentDirectory(to)
}
