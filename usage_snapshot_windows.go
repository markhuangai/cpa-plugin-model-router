//go:build windows && cgo

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/mattn/go-sqlite3"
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
	return withSnapshotConnection(ctx, source, "ro", func(src *sql.Conn) (err error) {
		if _, err = src.ExecContext(ctx, "BEGIN"); err != nil {
			return err
		}
		defer func() { _, e := src.ExecContext(context.Background(), "ROLLBACK"); err = snapshotCleanup(err, e) }()
		o.vfs = "win32"
		var high int64
		if err = src.QueryRowContext(ctx, "SELECT next_sequence FROM store_state WHERE id=1").Scan(&high); err != nil {
			return err
		}
		var mode string
		if err = src.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
			return err
		}
		o.journal = mode
		if mode != "wal" {
			return errLegacyJournal
		}
		o.decision = "accepted"
		return withSnapshotConnection(ctx, target, "rw", func(dst *sql.Conn) error {
			if o.pageLimit > 0 {
				if _, err := dst.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", o.pageLimit)); err != nil {
					return err
				}
			}
			return src.Raw(func(s any) error {
				return dst.Raw(func(d any) (err error) {
					copy, err := d.(*sqlite3.SQLiteConn).Backup("main", s.(*sqlite3.SQLiteConn), "main")
					if err != nil {
						return err
					}
					var stepCode int
					defer func() {
						finishErr, finishCode := windowsBackupResult(copy.Finish())
						if !repeatedBackupFailure(stepCode, finishCode) {
							err = snapshotCleanup(err, finishErr)
						}
					}()
					return o.stepLegacyBackup(ctx, func() (bool, error) {
						before := copy.Remaining()
						done, err := copy.Step(128)
						err, stepCode = windowsBackupResult(err)
						if !done && err == nil && copy.Remaining() == before {
							// The driver reports both BUSY and LOCKED as unfinished without an error.
							return false, errUsageOwnerBusy
						}
						return done, err
					})
				})
			})
		})
	})
}

func withSnapshotConnection(ctx context.Context, path, mode string, fn func(*sql.Conn) error) (err error) {
	uri := sqliteFileURL(path)
	uri.RawQuery = "mode=" + mode + "&vfs=win32&_busy_timeout=100"
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer func() { err = snapshotCleanup(err, db.Close()) }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { err = snapshotCleanup(err, conn.Close()) }()
	return fn(conn)
}

// go-sqlite3 v1.14.50 puts the full backup return value in Code alone.
func windowsBackupResult(err error) (error, int) {
	var e sqlite3.Error
	if !errors.As(err, &e) {
		return err, 0
	}
	code := int(e.Code)
	if e.ExtendedCode != 0 {
		code = int(e.ExtendedCode)
	}
	e.Code, e.ExtendedCode = sqlite3.ErrNo(code&255), sqlite3.ErrNoExtended(code)
	return e, code
}
