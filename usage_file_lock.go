package main

import (
	"errors"
	"io"
	"os"
	"time"

	"github.com/gofrs/flock"
)

// Byte zero is reserved for LockFileEx. The remaining format is immutable and
// never used as a generation token. Stable sidecars must never be unlinked.
const (
	usageLockHeader      = "CPA-Model-Router-SQLite-Readers/v1\n"
	usageLockSuffix      = ".lock"
	usageOpenGateSuffix  = ".open-gate"
	usageOpenGateTimeout = 5 * time.Second
	usageOpenGatePoll    = 25 * time.Millisecond
)

type usageFileLock struct {
	lock *flock.Flock
	file *os.File
}

// shared is the lifetime lock for a serving writer. Only verified cold open
// or repair uses an exclusive lifetime lock. A separate exclusive turnstile
// serializes open/late-attach around the EX -> SH conversion on Windows/Unix.
func acquireUsageFileLock(path string, shared, wait bool) (*usageFileLock, error) {
	var timeout time.Duration
	if wait {
		timeout = usageOpenGateTimeout
	}
	return acquireStorageSidecar(path+usageLockSuffix, shared, timeout, nil)
}

func acquireUsageOpenGate(path string) (*usageFileLock, error) {
	return acquireUsageOpenGateWithWait(path, nil)
}

func acquireUsageOpenGateWithWait(path string, waiting func()) (*usageFileLock, error) {
	return acquireUsageOpenGateWithTimeout(path, usageOpenGateTimeout, waiting)
}

func acquireUsageOpenGateWithTimeout(path string, timeout time.Duration, waiting func()) (*usageFileLock, error) {
	return acquireStorageSidecar(path+usageOpenGateSuffix, false, timeout, waiting)
}

// A native blocking lock can hang a registration indefinitely behind ongoing
// or stalled bootstrap. Only poll actual contention, not identity, ACL or
// I/O errors. A zero duration is a single nonblocking attempt.
func tryUsageSidecarLock(try func() (bool, error), timeout time.Duration, waiting func()) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		ok, err := try()
		if ok || err != nil {
			return ok, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		if waiting != nil {
			waiting()
			waiting = nil
			remaining = time.Until(deadline)
			if remaining <= 0 {
				return false, nil
			}
		}
		time.Sleep(min(remaining, usageOpenGatePoll))
		if !time.Now().Before(deadline) {
			return false, nil
		}
	}
}

func acquireStorageSidecar(name string, shared bool, timeout time.Duration, waiting func()) (*usageFileLock, error) {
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
	lock := flock.New(name, flock.SetFlag(os.O_RDWR), flock.SetPermissions(0600))
	try := lock.TryLock
	if shared {
		try = lock.TryRLock
	}
	ok, err := tryUsageSidecarLock(try, timeout, waiting)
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
	// Another creator can be preempted between CREATE_NEW and WriteAt. Wait
	// briefly for its single write; never overwrite an existing unknown file.
	for i := 0; i < 50 && fi.Size() == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		fi, err = f.Stat()
		if err != nil {
			return fail(err)
		}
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
