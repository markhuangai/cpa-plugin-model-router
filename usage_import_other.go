//go:build !linux && !darwin && !windows

package main

import (
	"errors"
	"os"
)

func upgradeFileID(string, os.FileInfo) (string, error) { return "", errors.ErrUnsupported }
