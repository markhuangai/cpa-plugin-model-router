package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func upgradeFileID(path string, info os.FileInfo) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	var st windows.ByHandleFileInformation
	actual, err := f.Stat()
	err = errors.Join(err, windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st), f.Close())
	if err != nil || !os.SameFile(actual, info) {
		return "", errors.Join(errUsageOwnerIdentity, err)
	}
	return fmt.Sprintf("%x-%x-%x", st.VolumeSerialNumber, st.FileIndexHigh, st.FileIndexLow), nil
}

func upgradeFreeBytes(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free uint64
	err = windows.GetDiskFreeSpaceEx(p, &free, nil, nil)
	return free, err
}
