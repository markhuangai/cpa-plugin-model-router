//go:build !(windows || aix || darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || solaris)

package main

import "os"

func probeUsageFileMetadata(string) (os.FileInfo, uint64, error) {
	return nil, 0, errUsageOwnerIdentity
}

func openLegacyReadOnly(string) (*os.File, error) { return nil, errUsageOwnerIdentity }
