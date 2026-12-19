package main

import (
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/mattn/go-sqlite3"
)

// Only an operator can attest that a separate, private, complete file set
// has no current or future old writer. V0.7.1 ignores our adjacent locks.
// The operator authorizes exactly the original main/WAL bytes, not the next
// file at this path; the transient SHM is never authoritative.
type offlineRecoveryIntent struct {
	Version int    `json:"version"`
	Main    string `json:"main_sha256"`
	WAL     string `json:"wal_sha256"` // "" means no authoritative WAL
	file    os.FileInfo
}

const offlineRecoverySuffix = ".offline-recovery.json"

var errRecoveryBareMode = errors.New("sidecar-free offline input is not proven to be rollback-mode SQLite")

func readOfflineRecoveryIntent(path string) (*offlineRecoveryIntent, error) {
	name := path + offlineRecoverySuffix
	fi, err := usageFileIdentity(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = privateRecoveryDir(filepath.Dir(path)); err != nil {
		return nil, errors.Join(errRecoveryPrivacy, err)
	}
	if fi.Size() > 1024 || runtime.GOOS != "windows" && fi.Mode().Perm()&0077 != 0 {
		return nil, errRecoveryPrivacy
	}
	if err = verifyRecoveryPrivateAccess(name, false); err != nil {
		return nil, err
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(fi, opened) {
		return nil, errors.Join(errRecoveryIdentity, err)
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return nil, err
	}
	if len(raw) > 1024 {
		return nil, errRecoveryIdentity
	}
	members, ok := recoveryJSONMembers(raw)
	var v offlineRecoveryIntent
	if !ok || len(members) != 3 ||
		!nonNullRecoveryMember(members["version"]) || json.Unmarshal(members["version"], &v.Version) != nil || v.Version != 1 ||
		!nonNullRecoveryMember(members["main_sha256"]) || json.Unmarshal(members["main_sha256"], &v.Main) != nil || !validOfflineSHA(v.Main) ||
		!nonNullRecoveryMember(members["wal_sha256"]) || json.Unmarshal(members["wal_sha256"], &v.WAL) != nil || v.WAL != "" && !validOfflineSHA(v.WAL) {
		return nil, errRecoveryIdentity
	}
	v.file = opened
	return &v, nil
}

func validOfflineSHA(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func (v *offlineRecoveryIntent) matches(source [3]recoveryFile) bool {
	return source[0].Present && source[0].SHA256 == v.Main && source[1].Present == (v.WAL != "") && source[1].SHA256 == v.WAL
}
func (v *offlineRecoveryIntent) consume(path string) error {
	name := path + offlineRecoverySuffix
	fi, err := usageFileIdentity(name)
	if err != nil || !os.SameFile(fi, v.file) {
		return errors.Join(errRecoveryIdentity, err)
	}
	return removeSynced(name)
}

// A copying or ready journal may still expose the original primary (also
// during our own link-before-unlink). Recheck writer admission there. The
// already removed original or installed stage instead follows resume parity.
func checkOfflineResumeWriter(path string, m *recoveryManifest) error {
	if m.Phase != "copying" && m.Phase != "ready" {
		return nil
	}
	// A ready, isolated WAL copy has already passed the stage read-only
	// proof before arriving here and has a durable fingerprint for the
	// complete original set. The install preflight validates every
	// original, including SHM presence/bytes at its public or archive name, before
	// moving a file or reopening the installed replacement. Reopening
	// the original even mode=ro here could recreate or change its sealed
	// SHM before we check it. Only copying still needs a WAL snapshot.
	if m.Phase == "ready" && m.IsolatedCopy && m.Original[1].Present {
		return nil
	}
	if m.Stage != "" {
		stage := filepath.Join(recoveryPrivateDir(path, m.ID), "stage-"+m.Stage)
		installed, err := sameRecoveryFile(path, stage)
		if err != nil || installed {
			return err
		}
	}
	if m.Phase == "ready" {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	return checkOfflineWriter(path, true, m.Original[1].Present, func(source [3]recoveryFile) bool {
		return source[0] == m.Original[0] && source[1] == m.Original[1]
	})
}

// Bind the authoritative bytes before asking SQLite to read a known WAL
// or after the collision check on a sidecar-free rollback file. No raw
// main descriptor may be opened and closed ahead of that Unix check:
// it could drop this process's SQLite record locks.
func verifyOfflineAuthority(path string, matches func([3]recoveryFile) bool) error {
	var source [3]recoveryFile
	for i, suffix := range []string{"", "-wal"} {
		fp, err := recoveryFingerprint(path + suffix)
		if err != nil {
			return err
		}
		source[i] = fp
	}
	if !matches(source) {
		return errRecoveryIdentity
	}
	return nil
}

func checkOfflineWriter(path string, managedAlias, authorizedWAL bool, matches func([3]recoveryFile) bool) error {
	entries, err := sqliteAdmissionSidecars(path)
	if err != nil {
		return err
	}
	// A new, absent, or misplaced WAL cannot change the type of lock
	// proof this exact operator intent or durable journal authorized.
	if (entries[0] != nil) != authorizedWAL {
		return errRecoveryIdentity
	}
	main, err := probeUsageFile(path, managedAlias)
	if err != nil {
		return err
	}
	if wal := entries[0]; wal != nil {
		walPageSize, err := verifiedOfflineWALPageSize(path+"-wal", wal)
		if err != nil {
			return err
		}
		if err = verifyOfflineAuthority(path, matches); err != nil {
			return err
		}
		// An adjacent WAL can set SQLite's observed mode before it reads
		// the primary header. Bind the physical mode and page size too.
		header, err := readOfflineSQLiteHeader(path, main)
		if err != nil {
			return err
		}
		pageSize := int64(binary.BigEndian.Uint16(header[16:18]))
		if pageSize == 1 {
			pageSize = 65536
		}
		if header[18] != 2 || header[19] != 2 || pageSize != walPageSize {
			return errRecoveryIdentity
		}
		// Never writable-open the authoritative WAL as a lock probe.
		return withRecoverySnapshot(path, func(tx *sql.Tx) error {
			var journal string
			var pageSize int64
			if err := tx.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
				return err
			}
			if err := tx.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
				return err
			}
			if pageSize != walPageSize || !strings.EqualFold(journal, "wal") {
				return errRecoveryIdentity
			}
			return nil
		})
	}
	if err = proveBareOfflineRollback(path, main); err != nil {
		return err
	}
	db, err := openExistingUsagePool(path)
	if err != nil {
		return err
	}
	tx, err := db.Begin() // BEGIN IMMEDIATE even if no rollback journal exists yet.
	if err == nil {
		err = tx.Rollback()
	}
	if err = errors.Join(err, closeRecoveryDB(db)); err != nil {
		return err
	}
	if err = requireBareRecoveryMain(path); err != nil {
		return err
	}
	return verifyOfflineAuthority(path, matches)
}

// Do not try an ordinary mode=ro open merely to discover whether a bare
// primary uses WAL: it can create sidecars. On stock Linux/macOS SQLite,
// built-in unix-excl still uses POSIX locks on a *read-only* file. Configure
// EXCLUSIVE before the first schema access. A WAL pager must acquire an
// exclusive (write) lock before opening its log, which cannot succeed on
// that read-only descriptor. A rollback reader may use a normal read lock.
// See https://sqlite.org/wal.html#use_of_wal_without_shared_memory.
func proveBareOfflineRollback(path string, expected os.FileInfo) error {
	if err := requireBareRecoveryMain(path); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux", "darwin":
		var journal string
		err := withRecoverySnapshotDSN(sqliteReadOnlyDSN(path)+"&vfs=unix-excl&_locking_mode=EXCLUSIVE", func(tx *sql.Tx) error {
			// Force pager/schema access; merely reading a default pragma
			// value must not count as evidence about the file.
			var tables int64
			if err := tx.QueryRow("SELECT COUNT(*) FROM sqlite_schema").Scan(&tables); err != nil {
				return err
			}
			return tx.QueryRow("PRAGMA journal_mode").Scan(&journal)
		})
		if err != nil || !strings.EqualFold(journal, "delete") {
			return errors.Join(errRecoveryBareMode, err)
		}
	case "windows":
		// Windows file locks are tied to the locking handle. Closing this
		// independent read handle cannot release another handle's lock.
		header, err := readOfflineSQLiteHeader(path, expected)
		if err != nil || header[18] != 1 || header[19] != 1 {
			return errors.Join(errRecoveryBareMode, err)
		}
	default:
		return errRecoveryBareMode
	}
	current, err := probeUsageFile(path, true)
	if err != nil || !sameOfflineFile(expected, current) {
		return errors.Join(errRecoveryIdentity, err)
	}
	return requireBareRecoveryMain(path)
}

// Only use this raw descriptor on a bound isolated WAL set, an unpublished
// stage/installed replacement, or Windows where closing it cannot drop
// another handle's locks. Keep it out of the Unix bare-original writer
// admission branch.
func readOfflineSQLiteHeader(path string, expected os.FileInfo) (header [20]byte, ret error) {
	f, err := os.Open(path)
	if err != nil {
		return header, err
	}
	defer func() { ret = errors.Join(ret, f.Close()) }()
	opened, err := f.Stat()
	if err != nil || !sameOfflineFile(expected, opened) {
		return header, errors.Join(errRecoveryIdentity, err)
	}
	if _, err = io.ReadFull(f, header[:]); err != nil || string(header[:16]) != "SQLite format 3\x00" {
		return header, errors.Join(errRecoveryIdentity, err)
	}
	return header, nil
}

func sameOfflineFile(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// Only unambiguous NOTADB may fall through to the separately verified
// bbolt migration. A join with any uncertain close, I/O or other result
// must not grant that permission, even when one leg is genuine NOTADB.
func sqliteNotDatabase(err error) bool {
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		members := group.Unwrap()
		if len(members) == 0 {
			return false
		}
		for _, cause := range members {
			if !sqliteNotDatabase(cause) {
				return false
			}
		}
		return true
	}
	if cause := errors.Unwrap(err); cause != nil {
		return sqliteNotDatabase(cause)
	}
	switch e := err.(type) {
	case sqlite3.Error:
		return e.Code == sqlite3.ErrNotADB
	case *sqlite3.Error:
		return e != nil && e.Code == sqlite3.ErrNotADB
	}
	return false
}
