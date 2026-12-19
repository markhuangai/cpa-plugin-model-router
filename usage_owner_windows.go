//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func probeUsageFileMetadata(path string) (os.FileInfo, uint64, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !before.Mode().IsRegular() {
		return nil, 0, errUsageOwnerIdentity
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() || !os.SameFile(fi, before) {
		return nil, 0, errUsageOwnerIdentity
	}
	links, err := usageFileLinks(f)
	return fi, links, err
}

func usageFileLinks(f *os.File) (uint64, error) {
	handle := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return 0, err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return 0, errUsageOwnerIdentity
	}
	// A short 8.3 name may address the same file without increasing the
	// hard-link count, but would cause us to append ".lock" to the wrong name.
	// Confirm the normalized basename on the opened handle before SQLite IO.
	var small [260]uint16
	buf := small[:]
	const fileNameNormalized = 0
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), fileNameNormalized)
	if err != nil {
		return 0, err
	}
	if n >= uint32(len(buf)) && n < 32768 {
		buf = make([]uint16, n+1)
		n, err = windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), fileNameNormalized)
	}
	if err != nil {
		return 0, err
	}
	if n == 0 || n >= uint32(len(buf)) || !strings.EqualFold(filepath.Base(windows.UTF16ToString(buf[:n])), filepath.Base(f.Name())) {
		return 0, errUsageOwnerIdentity
	}
	return uint64(info.NumberOfLinks), nil
}

func openLegacyReadOnly(path string) (*os.File, error) {
	p, err := usageWindowsFilename(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "read legacy artifact", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

func renameLegacyNoReplace(from, to string) error {
	oldPath, err := usageWindowsFilename(from)
	if err != nil {
		return err
	}
	newPath, err := usageWindowsFilename(to)
	if err != nil {
		return err
	}
	// No MOVEFILE_REPLACE_EXISTING or cross-volume copy/delete fallback.
	return windows.MoveFileEx(oldPath, newPath, 0)
}
