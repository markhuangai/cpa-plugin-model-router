//go:build integration && cgo && (linux || darwin)

package main

/*
#define _GNU_SOURCE
#include "usage_snapshot_unix.h"

typedef struct sqlite3_stmt sqlite3_stmt;

static int fixtureExec(legacy_reader *b,const char *sql) {
    return b->exec(b->dst,sql,NULL,NULL,NULL);
}

static int fixtureCheckpoint(legacy_reader *b,uintptr_t base,int *frames,int *written) {
    int (*checkpoint)(sqlite3*,const char*,int,int*,int*) = legacySymbol(b->lib,base,"sqlite3_wal_checkpoint_v2");
    if (!checkpoint) return -1;
    return checkpoint(b->dst,"main",0,frames,written);
}

// Hold a real unfinished statement across close, then release it before dropping the loader reference.
static int fixtureBusyClose(legacy_reader *b, uintptr_t base) {
    int (*prepare)(sqlite3*,const char*,int,sqlite3_stmt**,const char**) = legacySymbol(b->lib,base,"sqlite3_prepare_v2");
    int (*finalize)(sqlite3_stmt*) = legacySymbol(b->lib,base,"sqlite3_finalize");
    sqlite3_stmt *stmt = NULL;
    if (!prepare || !finalize || prepare(b->dst,"SELECT 1",-1,&stmt,NULL)) return -1;
    int rc = b->close(b->dst);
    if (!rc) { b->dst = NULL; return -1; }
    if (finalize(stmt)) return -1;
    return rc;
}

static int fixtureContention(legacy_reader *b, const char *path) {
    int rc = b->open_v2(path, &b->src, 0x2000000 | 0x10000 | 0x1000000 | 2, "unix");
    if (rc || b->exec(b->src,"BEGIN IMMEDIATE",NULL,NULL,NULL)) return -1;
    return b->exec(b->dst,"BEGIN IMMEDIATE",NULL,NULL,NULL);
}

static int fixtureUniqueViolation(legacy_reader *b) {
    return b->exec(b->dst,"CREATE TEMP TABLE ids(id INTEGER PRIMARY KEY); INSERT INTO ids VALUES(1),(1)",NULL,NULL,NULL);
}
*/
import "C"

import (
	"errors"
	"unsafe"

	"github.com/mattn/go-sqlite3"
)

func probeLegacyRuntime(image legacyImage, db, probe string) (err error) {
	w, err := openFixtureWriter(image, db, probe)
	if err != nil {
		return err
	}
	defer func() { err = snapshotCleanup(err, w.close()) }()
	switch probe {
	case "failed_cleanup":
		rc := C.fixtureBusyClose(w.b, C.uintptr_t(w.base))
		if rc != 5 {
			return errors.New("expected SQLITE_BUSY on unfinished statement")
		}
		return snapshotCleanup(nil, legacyCloseError(0, int(rc), 0))
	case "contention":
		path := C.CString(db)
		defer C.free(unsafe.Pointer(path))
		rc := C.fixtureContention(w.b, path)
		if rc != 5 {
			return errors.New("second writer did not return SQLITE_BUSY")
		}
		return legacySQLiteError(rc)
	case "extended_code":
		return legacySQLiteError(C.fixtureUniqueViolation(w.b))
	}
	return nil
}

type snapshotWriter struct {
	b    *C.legacy_reader
	base uintptr
}

func openSnapshotWriter(image legacyImage, path string) (*snapshotWriter, error) {
	return openFixtureWriter(image, path, "")
}

func openFixtureWriter(image legacyImage, path, probe string) (w *snapshotWriter, err error) {
	if err = image.verify(); err != nil {
		return nil, err
	}
	b := (*C.legacy_reader)(C.calloc(1, C.sizeof_legacy_reader))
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
	base, threads, vfsName := image.base, 1, "unix"
	switch probe {
	case "symbol_origin_mismatch":
		base++
	case "incompatible_sqlite_build":
		source += " (different build)"
	case "incompatible_thread_mode":
		threads = 2
	case "unsupported_vfs":
		vfsName = "unix-excl"
	}
	library, id := C.CString(image.path), C.CString(source)
	defer C.free(unsafe.Pointer(library))
	defer C.free(unsafe.Pointer(id))
	if err = legacyBindingError(int(C.bindLegacy(b, library, C.uintptr_t(base), id, C.int(threads)))); err != nil {
		return nil, err
	}
	db, vfs := C.CString(path), C.CString(vfsName)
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
	return legacyCloseError(int(rc.src), int(rc.dst), int(rc.unload))
}
