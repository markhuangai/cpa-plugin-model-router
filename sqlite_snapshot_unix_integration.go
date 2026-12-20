//go:build integration && cgo && (linux || darwin)

package main

/*
#define _GNU_SOURCE
#include "usage_snapshot_unix.h"

typedef struct sqlite3_stmt sqlite3_stmt;

static int fixtureExec(legacy_backup *b,const char *sql) {
    return b->exec(b->dst,sql,NULL,NULL,NULL);
}

static int fixtureCheckpoint(legacy_backup *b,uintptr_t base,int *frames,int *written) {
    int (*checkpoint)(sqlite3*,const char*,int,int*,int*) = legacySymbol(b->lib,base,"sqlite3_wal_checkpoint_v2");
    if (!checkpoint) return -1;
    return checkpoint(b->dst,"main",0,frames,written);
}

// Hold a real unfinished statement across close, then release it before dropping the loader reference.
static int fixtureBusyClose(legacy_backup *b, uintptr_t base) {
    int (*prepare)(sqlite3*,const char*,int,sqlite3_stmt**,const char**) = legacySymbol(b->lib,base,"sqlite3_prepare_v2");
    int (*finalize)(sqlite3_stmt*) = legacySymbol(b->lib,base,"sqlite3_finalize");
    sqlite3_stmt *stmt = NULL;
    if (!prepare || !finalize || prepare(b->dst,"SELECT 1",-1,&stmt,NULL)) return -1;
    int rc = b->close(b->dst);
    if (!rc) { b->dst = NULL; return -1; }
    if (finalize(stmt)) return -1;
    return rc;
}

static int fixtureReadOnlyDestination(legacy_backup *b, const char *path) {
    return b->open_v2(path, &b->dst, 0x2000000 | 0x10000 | 0x1000000 | 1, "unix");
}

static int fixtureContention(legacy_backup *b, const char *path) {
    int rc = b->open_v2(path, &b->src, 0x2000000 | 0x10000 | 0x1000000 | 2, "unix");
    if (rc || b->exec(b->src,"BEGIN IMMEDIATE",NULL,NULL,NULL)) return -1;
    return b->exec(b->dst,"BEGIN IMMEDIATE",NULL,NULL,NULL);
}

static int fixtureUniqueViolation(legacy_backup *b) {
    return b->exec(b->dst,"CREATE TEMP TABLE ids(id INTEGER PRIMARY KEY); INSERT INTO ids VALUES(1),(1)",NULL,NULL,NULL);
}
*/
import "C"

import (
	"errors"
	"unsafe"

	"github.com/mattn/go-sqlite3"
)

func probeLegacyRuntime(image legacyImage, live, db, probe string, o *snapshotObservation) (err error) {
	if err = image.verify(); err != nil {
		return err
	}
	_, _, source := sqlite3.Version()
	base, threads := image.base, 1
	switch probe {
	case "symbol_origin_mismatch":
		base++
	case "incompatible_sqlite_build":
		source += " (different build)"
	case "incompatible_thread_mode":
		threads = 2
	}
	b := (*C.legacy_backup)(C.calloc(1, C.sizeof_legacy_backup))
	if b == nil {
		return errors.New("cannot allocate runtime probe")
	}
	defer o.closeLegacyBackup(b, &err)
	library, id := C.CString(image.path), C.CString(source)
	defer C.free(unsafe.Pointer(library))
	defer C.free(unsafe.Pointer(id))
	if err = legacyBindingError(int(C.bindLegacy(b, library, C.uintptr_t(base), id, C.int(threads)))); err != nil {
		return err
	}
	vfs := "unix"
	if probe == "unsupported_vfs" {
		vfs = "unix-excl"
	}
	path, name := C.CString(db), C.CString(vfs)
	defer C.free(unsafe.Pointer(path))
	defer C.free(unsafe.Pointer(name))
	if probe == "readonly_step" {
		src := C.CString(live)
		defer C.free(unsafe.Pointer(src))
		if rc := C.legacyOpen(b, src, 1, name); rc != 0 {
			return errors.New("cannot open fixture WAL source")
		}
		if rc := C.fixtureReadOnlyDestination(b, path); rc != 0 {
			return errors.New("cannot open read-only destination")
		}
		if rc := C.legacyBegin(b); rc != 0 {
			return errors.New("cannot start read-only backup")
		}
		o.decision = "accepted"
		rc := C.legacyStep(b)
		if rc&255 != 8 {
			return errors.New("expected SQLITE_READONLY from backup step")
		}
		return legacySQLiteError(rc)
	}
	if rc := C.legacyOpen(b, path, 0, name); rc != 0 {
		return legacySQLiteError(rc)
	}
	switch probe {
	case "failed_cleanup":
		rc := C.fixtureBusyClose(b, C.uintptr_t(base))
		if rc != 5 {
			return errors.New("expected SQLITE_BUSY on unfinished statement")
		}
		return snapshotCleanup(nil, legacyCloseError(0, 0, int(rc), 0))
	case "contention":
		rc := C.fixtureContention(b, path)
		if rc != 5 {
			return errors.New("second writer did not return SQLITE_BUSY")
		}
		return legacySQLiteError(rc)
	case "extended_code":
		return legacySQLiteError(C.fixtureUniqueViolation(b))
	}
	return nil
}

type snapshotWriter struct {
	b    *C.legacy_backup
	base uintptr
}

func openSnapshotWriter(image legacyImage, path string) (w *snapshotWriter, err error) {
	if err = image.verify(); err != nil {
		return nil, err
	}
	b := (*C.legacy_backup)(C.calloc(1, C.sizeof_legacy_backup))
	if b == nil {
		return nil, errors.New("cannot allocate writer")
	}
	writer := &snapshotWriter{b, image.base}
	defer func() {
		if err != nil {
			err = errors.Join(err, writer.close())
		}
	}()
	_, _, source := sqlite3.Version()
	library, id := C.CString(image.path), C.CString(source)
	defer C.free(unsafe.Pointer(library))
	defer C.free(unsafe.Pointer(id))
	if err = legacyBindingError(int(C.bindLegacy(b, library, C.uintptr_t(image.base), id, 1))); err != nil {
		return nil, err
	}
	db, vfs := C.CString(path), C.CString("unix")
	defer C.free(unsafe.Pointer(db))
	defer C.free(unsafe.Pointer(vfs))
	if rc := C.legacyOpen(b, db, 0, vfs); rc != 0 {
		return nil, legacySQLiteError(rc)
	}
	return writer, nil
}

func (w *snapshotWriter) exec(query string) error {
	sql := C.CString(query)
	defer C.free(unsafe.Pointer(sql))
	return legacySQLiteError(C.fixtureExec(w.b, sql))
}

func (w *snapshotWriter) checkpoint() (int, int, error) {
	var frames, written C.int
	rc := C.fixtureCheckpoint(w.b, C.uintptr_t(w.base), &frames, &written)
	return int(frames), int(written), legacySQLiteError(rc)
}

func (w *snapshotWriter) close() error {
	rc := C.legacyClose(w.b)
	return legacyCloseError(int(rc.finish), int(rc.src), int(rc.dst), int(rc.unload))
}
