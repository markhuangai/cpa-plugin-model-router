//go:build linux && cgo

package main

import (
	"bufio"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func (image legacyImage) mappedFile(info os.FileInfo) (match bool) {
	// OverlayFS can report different devices in stat and procfs, so compare both mappings in procfs.
	library, err := openLegacyReadOnly(image.path)
	if err != nil {
		return false
	}
	defer func() {
		if library.Close() != nil {
			match = false
		}
	}()
	opened, err := library.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() == 0 {
		return false
	}
	size := uintptr(os.Getpagesize())
	probe, err := unix.MmapPtr(int(library.Fd()), 0, nil, size, unix.PROT_NONE, unix.MAP_PRIVATE)
	if err != nil {
		return false
	}
	defer func() {
		if unix.MunmapPtr(probe, size) != nil {
			match = false
		}
	}()
	type identity struct {
		major, minor uint32
		inode        uint64
	}
	var resident, reference identity
	maps, err := os.Open("/proc/self/maps")
	if err != nil {
		return false
	}
	defer func() {
		if maps.Close() != nil {
			match = false
		}
	}()
	scanner := bufio.NewScanner(maps)
	for scanner.Scan() {
		var start, end, offset uint64
		var key identity
		var perm string
		n, err := fmt.Sscanf(scanner.Text(), "%x-%x %s %x %x:%x %d", &start, &end, &perm, &offset, &key.major, &key.minor, &key.inode)
		if err != nil || n != 7 || offset != 0 || key.inode == 0 {
			continue
		}
		switch start {
		case uint64(image.base):
			resident = key
		case uint64(uintptr(probe)):
			reference = key
		}
	}
	return scanner.Err() == nil && resident.inode != 0 && resident == reference
}
