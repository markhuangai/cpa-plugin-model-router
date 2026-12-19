//go:build !windows && (aix || darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || solaris)

package main

import (
	"os"
	"syscall"
)

// Never open/close a raw descriptor on a live SQLite file here: on Unix
// that would drop this process's fcntl locks held by SQLite connections.
func probeUsageFileMetadata(path string) (os.FileInfo, uint64, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !before.Mode().IsRegular() {
		return nil, 0, errUsageOwnerIdentity
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return nil, 0, errUsageOwnerIdentity
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, 0, errUsageOwnerIdentity
	}
	return info, uint64(stat.Nlink), nil
}

func openLegacyReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
