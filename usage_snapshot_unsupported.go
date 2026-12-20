//go:build !cgo || (!darwin && !linux && !windows)

package main

import (
	"context"
	"os"
)

func residentLegacyImage() (legacyImage, error) { return legacyImage{}, errLegacyOwner }
func (legacyImage) mappedFile(os.FileInfo) bool { return false }
func allStorageReleased(legacyImage) bool       { return false }

func (legacyImage) read(context.Context, string, func(usageQuery) error) error { return errLegacyOwner }

func storageOwner(legacyImage) (legacyImage, error) { return legacyImage{}, errLegacyOwner }
