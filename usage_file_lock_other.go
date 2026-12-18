//go:build !windows

package main

import "os"

// The caller has already resolved the parent directory. Do not open a raw
// database descriptor for normalization on Unix: closing it could release
// process-associated SQLite record locks.
func canonicalUsageLockPath(path string) (string, error) { return path, nil }

func createUsageLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
}

func openUsageLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR, 0)
}

func verifyUsageLockPrivacy(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errUsageOwnerIdentity
	}
	return nil
}
