//go:build !cgo || (!darwin && !linux && !windows)

package main

import (
	"context"
	"os"
)

func residentLegacyImage() (legacyImage, error) { return legacyImage{}, errLegacyOwner }
func (legacyImage) mappedFile(os.FileInfo) bool { return false }
func (legacyImage) backup(context.Context, string, string, *snapshotObservation) error {
	return errLegacyOwner
}

func allStorageReleased(legacyImage) bool { return false }
