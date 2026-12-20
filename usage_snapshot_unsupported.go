//go:build !cgo || (!darwin && !linux && !windows)

package main

import (
	"context"
	"os"
)

func storageOwner() (legacyImage, error)                                       { return legacyImage{}, nil }
func (legacyImage) mappedFile(os.FileInfo) bool                                { return false }
func (legacyImage) read(context.Context, string, func(usageQuery) error) error { return errLegacyOwner }
