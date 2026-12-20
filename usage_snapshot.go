package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/markhuangai/cpa-plugin-model-router/internal/legacyreader"
)

var (
	errLegacyOwner   = errors.New("cannot verify the resident v0.7.1 SQLite owner")
	errLegacyDigest  = fmt.Errorf("%w: digest mismatch", errLegacyOwner)
	errLegacySymbols = fmt.Errorf("%w: symbol origin", errLegacyOwner)
	errLegacyBuild   = fmt.Errorf("%w: SQLite build", errLegacyOwner)
	errLegacyThread  = fmt.Errorf("%w: SQLite threading", errLegacyOwner)
	errLegacyVFS     = fmt.Errorf("%w: unsupported VFS", errLegacyOwner)
	errLegacyJournal = fmt.Errorf("%w: unsupported journal", errLegacyOwner)
	errLegacyCleanup = errors.New("legacy snapshot cleanup failed")
)

func snapshotCleanup(err, closeErr error) error {
	if closeErr == nil {
		return err
	}
	return errors.Join(err, errLegacyCleanup, closeErr)
}

func publishedLegacyDigest() string {
	return map[string]string{
		"linux/amd64":   "bfecfda7fc2fca131cea0a23bcf9d9f29119bd6f9e67d58c8b86ae5b6811be08",
		"linux/arm64":   "27f16dc8e4c6435981814db938061ec983d438076dfc80cd152a0fdb084eb23e",
		"darwin/amd64":  "bdd1b2852ac489ea86b0ef1fe2f8567ade325c3188a1425ee2f607e855a752dc",
		"darwin/arm64":  "bf2a4a8ed024e7226e09f4d6d3a44bc598cba40f0e21b22faaf625f17a958b85",
		"windows/amd64": "e39be9da72431dc756616f8af5b6e1ad42e797ed04c205f0a043e9958e0b1eaa",
		"windows/arm64": "91dd010ddbb3515edf80e1a8088295d6012a7620014b32a2f650f74ad2b659f1",
	}[runtime.GOOS+"/"+runtime.GOARCH]
}

type legacyImage struct {
	path  string
	base  uintptr
	peers int
}

// The shadow name is only a discovery hint. Match the mapped file before hashing it.
func (image legacyImage) verify() error {
	if image.base == 0 || !filepath.IsAbs(image.path) {
		return errLegacyOwner
	}
	fi, err := usageFileIdentity(image.path)
	if err != nil || !image.mappedFile(fi) {
		return errors.Join(errLegacyOwner, err)
	}
	digest, err := sha256File(image.path)
	if err != nil || digest == "" || !acceptLegacyDigest(digest) {
		return errors.Join(errLegacyDigest, err)
	}
	after, err := usageFileIdentity(image.path)
	if err != nil || !os.SameFile(fi, after) || fi.Size() != after.Size() || !fi.ModTime().Equal(after.ModTime()) {
		return errors.Join(errLegacyOwner, err)
	}
	return nil
}

func verifySnapshotIdentity(path string, before os.FileInfo) error {
	after, err := usageFileIdentity(path)
	if err != nil || !os.SameFile(before, after) {
		return errors.Join(errUsageOwnerIdentity, err)
	}
	return nil
}

func readLegacyFile(ctx context.Context, path string, cold bool, visit func(usageQuery) error) error {
	return withRecoverySnapshot(path, func(tx *sql.Tx) error {
		var mode string
		if err := tx.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
			return err
		}
		if mode != "wal" && !(cold && mode == "delete") {
			return errLegacyJournal
		}
		return visit(legacyreader.Query(ctx, tx))
	})
}
