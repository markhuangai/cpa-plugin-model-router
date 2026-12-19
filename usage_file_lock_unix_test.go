//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// Unix SQLite uses process-associated POSIX byte-range locks on the main
// database. A duplicate raw descriptor closed in this process would silently
// release such a lock. Use an unrelated synthetic file, never a deployed DB.
func TestSQLiteFileIdentityDoesNotInvalidateProcessRecordLock(t *testing.T) {
	const variable = "CPA_ROUTER_STAT_LOCK_CHILD"
	held := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 1073741824, Len: 1}
	if path := os.Getenv(variable); path != "" {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		err = syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &held)
		if !errors.Is(err, syscall.EACCES) && !errors.Is(err, syscall.EAGAIN) {
			t.Fatalf("identity probe released another descriptor's POSIX record lock: %v", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "identity-fixture")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &held); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := usageFileIdentity(path); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSQLiteFileIdentityDoesNotInvalidateProcessRecordLock$", "-test.count=1")
	cmd.Env = append(os.Environ(), variable+"="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("POSIX lock observer: %s: %v", out, err)
	}
}
