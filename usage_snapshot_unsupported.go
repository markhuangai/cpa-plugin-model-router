//go:build !cgo || (!darwin && !linux && !windows)

package main

import (
	"context"
	"os"
)

func storagePeers() ([]legacyImage, int, error)                                { return nil, 0, nil }
func (legacyImage) mappedFile(os.FileInfo) bool                                { return false }
func (legacyImage) read(context.Context, string, func(usageQuery) error) error { return errLegacyOwner }
