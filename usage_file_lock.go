package main

import (
	"errors"
	"io"
	"os"

	"github.com/gofrs/flock"
)

// Byte zero is reserved for LockFileEx. The remaining format is immutable and
// never used as a generation token. Stable sidecars must never be unlinked.
const (
	usageLockHeader = "CPA-Model-Router-SQLite-Readers/v1\n"
	usageLockSuffix = ".lock"
)

type usageFileLock struct {
	lock *flock.Flock
	file *os.File
}

// A single runtime shares one pool. Other runtimes must wait until its final close.
func acquireUsageFileLock(path string) (*usageFileLock, error) {
	return acquireStorageSidecar(path + usageLockSuffix)
}

func acquireStorageSidecar(name string) (*usageFileLock, error) {
	f, err := createUsageLockFile(name)
	if err == nil {
		if err = verifyUsageLockPrivacy(f); err == nil {
			var n int
			n, err = f.WriteAt([]byte(usageLockHeader), 1)
			if err == nil && n != len(usageLockHeader) {
				err = io.ErrShortWrite
			}
			if err == nil {
				err = f.Sync()
			}
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	before, err := usageFileIdentity(name)
	if err != nil {
		return nil, err
	}
	// Closing even a probe descriptor for a live SQLite database can drop POSIX locks.
	if before.Size() != int64(len(usageLockHeader)+1) {
		return nil, errUsageOwnerIdentity
	}
	lock := flock.New(name, flock.SetFlag(os.O_RDWR), flock.SetPermissions(0600))
	ok, err := lock.TryLock()
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	if !ok {
		return nil, errors.Join(errUsageOwnerBusy, lock.Close())
	}
	f, err = openUsageLockFile(name)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	fail := func(e error) (*usageFileLock, error) { return nil, errors.Join(e, f.Close(), lock.Close()) }
	after, err := usageFileIdentity(name)
	if err != nil || !os.SameFile(before, after) {
		return fail(errors.Join(err, errUsageOwnerIdentity))
	}
	fi, err := f.Stat()
	if err != nil || !os.SameFile(before, fi) {
		return fail(errors.Join(err, errUsageOwnerIdentity))
	}
	if err = verifyUsageLockPrivacy(f); err != nil {
		return fail(err)
	}
	if fi.Size() != int64(len(usageLockHeader)+1) {
		return fail(errUsageOwnerIdentity)
	}
	raw := make([]byte, len(usageLockHeader))
	if _, err = f.ReadAt(raw, 1); err != nil || string(raw) != usageLockHeader {
		return fail(errors.Join(err, errUsageOwnerIdentity))
	}
	return &usageFileLock{lock, f}, nil
}
func (g *usageFileLock) Close() error {
	if g == nil {
		return nil
	}
	return errors.Join(g.file.Close(), g.lock.Close())
}
