//go:build windows && cgo

package main

import (
	"context"
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

var currentModuleAnchor uint16

func residentRouterImage(index int) (result legacyImage, err error) {
	var self windows.Handle
	if err = windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS|windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, &currentModuleAnchor, &self); err != nil {
		return result, err
	}
	modules, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPMODULE, windows.GetCurrentProcessId())
	if err != nil {
		return result, err
	}
	defer func() { err = snapshotCleanup(err, windows.CloseHandle(modules)) }()
	entry := windows.ModuleEntry32{Size: uint32(windows.SizeofModuleEntry32)}
	for err = windows.Module32First(modules, &entry); err == nil; err = windows.Module32Next(modules, &entry) {
		if entry.ModuleHandle == self || !strings.HasPrefix(strings.ToLower(windows.UTF16ToString(entry.Module[:])), "cliproxy-plugin-model-router-") {
			continue
		}
		result.peers++
		if result.peers != index+1 {
			continue
		}
		result = legacyImage{peers: result.peers, path: windows.UTF16ToString(entry.ExePath[:]), base: entry.ModBaseAddr}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return legacyImage{}, err
	}
	if result.peers <= index || result.base == 0 {
		return result, errLegacyOwner
	}
	return result, nil
}

func (image legacyImage) mappedFile(info os.FileInfo) bool {
	buf := make([]uint16, 32768)
	n, err := windows.GetModuleFileName(windows.Handle(image.base), &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) >= len(buf) {
		return false
	}
	mapped, err := usageFileIdentity(windows.UTF16ToString(buf[:n]))
	return err == nil && os.SameFile(mapped, info)
}

func (image legacyImage) backup(ctx context.Context, source, target string, o *snapshotObservation) (err error) {
	name, err := windows.UTF16PtrFromString(image.path)
	if err != nil {
		return err
	}
	var owner windows.Handle
	if err = windows.GetModuleHandleEx(0, name, &owner); err != nil {
		return err
	}
	defer func() { err = snapshotCleanup(err, windows.FreeLibrary(owner)); o.cleanup = "complete" }()
	if uintptr(owner) != image.base {
		return errLegacyOwner
	}
	return backupSQLite(ctx, source, target, o)
}
