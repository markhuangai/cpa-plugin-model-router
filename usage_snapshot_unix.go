//go:build cgo && (linux || darwin)

package main

/*
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdint.h>
#include <string.h>
#include <stdlib.h>
#include <limits.h>
#ifdef __linux__
#include <link.h>
#else
#include <mach-o/dyld.h>
#endif

typedef struct {
    uintptr_t base, self;
    int count, index;
    char path[PATH_MAX];
} legacy_image;

static void considerLegacyImage(legacy_image *image, uintptr_t base, const char *path) {
    if (!path || base == image->self) return;
    const char *name = strrchr(path, '/');
    name = name ? name + 1 : path;
    const char prefix[] = "cliproxy-plugin-model-router-";
    if (strncmp(name, prefix, sizeof(prefix)-1)) return;
    if (image->count++ != image->index) return;
    if (strlen(path) >= sizeof(image->path)) return;
    image->base = base;
    strcpy(image->path, path);
}
#ifdef __linux__
static int legacyVisit(struct dl_phdr_info *info, size_t size, void *arg) {
    considerLegacyImage(arg, info->dlpi_addr, info->dlpi_name);
    return 0;
}
#endif

static int findLegacyImage(legacy_image *image) {
    Dl_info self;
    if (!dladdr((void*)findLegacyImage, &self)) return -1;
    image->self = (uintptr_t)self.dli_fbase;
#ifdef __linux__
    dl_iterate_phdr(legacyVisit, image);
#else
    uint32_t count = _dyld_image_count();
    for (uint32_t i = 0; i < count; ++i)
        considerLegacyImage(image, (uintptr_t)_dyld_get_image_header(i), _dyld_get_image_name(i));
    if (count != _dyld_image_count()) return -1;
#endif
    return image->count;
}

#include "usage_snapshot_unix.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"unsafe"

	"github.com/mattn/go-sqlite3"
)

func legacySQLiteError(rc C.int) error {
	switch rc {
	case 0:
		return nil
	case -1:
		return errLegacyVFS
	case -2:
		return errLegacyJournal
	}
	e := sqlite3.Error{Code: sqlite3.ErrNo(rc & 255), ExtendedCode: sqlite3.ErrNoExtended(rc)}
	if e.Code == sqlite3.ErrBusy || e.Code == sqlite3.ErrLocked {
		return errors.Join(errUsageOwnerBusy, e)
	}
	return e
}

func residentRouterImage(index int) (legacyImage, error) {
	var found C.legacy_image
	found.index = C.int(index)
	peers := int(C.findLegacyImage(&found))
	if peers <= index || found.base == 0 {
		return legacyImage{peers: peers}, errLegacyOwner
	}
	return legacyImage{peers: peers, path: C.GoString(&found.path[0]), base: uintptr(found.base)}, nil
}

func legacyBindingError(rc int) error {
	switch rc {
	case 1:
		return nil
	case -1:
		return errLegacyThread
	case -2:
		return errLegacyBuild
	default:
		return errLegacySymbols
	}
}

func legacyCloseError(src, dst, unload int) error {
	var err error
	for _, rc := range []int{src, dst} {
		if rc != 0 {
			err = errors.Join(err, legacySQLiteError(C.int(rc)))
		}
	}
	if unload != 0 {
		err = errors.Join(err, errors.New("legacy unload failed"))
	}
	if err != nil {
		return fmt.Errorf("legacy cleanup source=%d destination=%d unload=%d: %w", src, dst, unload, err)
	}
	return nil
}

func closeLegacyReader(b *C.legacy_reader, err *error) {
	rc := C.legacyClose(b)
	*err = snapshotCleanup(*err, legacyCloseError(int(rc.src), int(rc.dst), int(rc.unload)))
}

func (image legacyImage) read(ctx context.Context, source string, visit func(usageQuery) error) (err error) {
	b := (*C.legacy_reader)(C.calloc(1, C.sizeof_legacy_reader))
	if b == nil {
		return errLegacyOwner
	}
	defer closeLegacyReader(b, &err)
	_, _, id := sqlite3.Version()
	path, version := C.CString(image.path), C.CString(id)
	defer C.free(unsafe.Pointer(path))
	defer C.free(unsafe.Pointer(version))
	if err = legacyBindingError(int(C.bindLegacy(b, path, C.uintptr_t(image.base), version, 1))); err != nil {
		return err
	}
	src := C.CString(source)
	defer C.free(unsafe.Pointer(src))

	vfs := C.CString("unix")
	defer C.free(unsafe.Pointer(vfs))
	if rc := C.legacyOpen(b, src, 1, vfs); rc != 0 {
		return fmt.Errorf("open legacy source: %w", legacySQLiteError(rc))
	}
	return visit(func(sql string, n int, row func([]any) error) (err error) {
		query := C.CString(sql)
		defer C.free(unsafe.Pointer(query))
		var stmt *C.sqlite3_stmt
		if rc := C.legacyPrepare(b, query, &stmt); rc != 0 {
			return legacySQLiteError(rc)
		}
		defer func() {
			if rc := C.legacyFinalize(b, stmt); rc != 0 && err == nil {
				err = legacySQLiteError(rc)
			}
		}()
		values := make([]C.legacy_value, n)
		fields := make([]any, n)
		for ctx.Err() == nil {
			switch rc := C.legacyRow(b, stmt, &values[0], C.int(n)); rc {
			case 101:
				return nil
			case 100:
			default:
				return legacySQLiteError(rc)
			}
			for i, v := range values {
				switch v.kind {
				case 1:
					fields[i] = int64(v.number)
				case 3:
					fields[i] = C.GoStringN((*C.char)(v.bytes), v.size)
				case 4:
					fields[i] = C.GoBytes(v.bytes, v.size)
				case 5:
					fields[i] = nil
				default:
					fields[i] = float64(0)
				}
			}
			if err = row(fields); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}
