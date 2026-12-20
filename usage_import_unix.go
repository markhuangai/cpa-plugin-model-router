//go:build linux || darwin

package main

import (
	"fmt"
	"os"
	"syscall"
)

func upgradeFileID(_ string, info os.FileInfo) (string, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errUsageOwnerIdentity
	}
	return fmt.Sprintf("%x-%x", st.Dev, st.Ino), nil
}
