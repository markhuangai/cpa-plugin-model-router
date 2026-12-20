#pragma once
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

// Public signatures from the pinned SQLite header. Keep every object and call in one engine.
typedef struct sqlite3 sqlite3;
typedef struct sqlite3_stmt sqlite3_stmt;
typedef struct legacy_reader {
    void *lib;
    sqlite3 *src, *dst;
    const char *(*sourceid)(void);
    int (*threadsafe)(void);
    int (*open_v2)(const char*,sqlite3**,int,const char*);
    int (*exec)(sqlite3*,const char*,int(*)(void*,int,char**,char**),void*,char**);
    int (*file_control)(sqlite3*,const char*,int,void*);
    void (*free)(void*);
    int (*close)(sqlite3*);
    int (*extended_errcode)(sqlite3*);
    int (*prepare_v2)(sqlite3*,const char*,int,sqlite3_stmt**,const char**);
    int (*step)(sqlite3_stmt*);
    int (*finalize)(sqlite3_stmt*);
    int (*column_count)(sqlite3_stmt*);
    int (*column_type)(sqlite3_stmt*,int);
    int64_t (*column_int64)(sqlite3_stmt*,int);
    const void *(*column_blob)(sqlite3_stmt*,int);
    int (*column_bytes)(sqlite3_stmt*,int);
    int journal;
} legacy_reader;

static void *legacySymbol(void *lib, uintptr_t base, const char *name) {
    void *fn = dlsym(lib, name);
    Dl_info info;
    if (!fn || !dladdr(fn, &info) || (uintptr_t)info.dli_fbase != base) return NULL;
    return fn;
}

static int bindLegacy(legacy_reader *b, const char *path, uintptr_t base, const char *source, int threadMode) {
    b->lib = dlopen(path, RTLD_NOLOAD | RTLD_NOW | RTLD_LOCAL);
    if (!b->lib || !legacySymbol(b->lib,base,"ModelRouterPluginCall") ||
        !legacySymbol(b->lib,base,"cliproxy_plugin_init")) return 0;
#define LEGACY_BIND(fn) if (!(b->fn = legacySymbol(b->lib, base, "sqlite3_" #fn))) return 0
    LEGACY_BIND(sourceid);
    LEGACY_BIND(threadsafe);
    LEGACY_BIND(open_v2);
    LEGACY_BIND(exec);
    LEGACY_BIND(file_control);
    LEGACY_BIND(free);
    LEGACY_BIND(close);
    LEGACY_BIND(extended_errcode);
    LEGACY_BIND(prepare_v2);
    LEGACY_BIND(step);
    LEGACY_BIND(finalize);
    LEGACY_BIND(column_count);
    LEGACY_BIND(column_type);
    LEGACY_BIND(column_int64);
    LEGACY_BIND(column_blob);
    LEGACY_BIND(column_bytes);
#undef LEGACY_BIND
    if (b->threadsafe() != threadMode) return -1;
    if (strcmp(source, b->sourceid())) return -2;
    return 1;
}

static int legacyWAL(void *arg, int n, char **values, char **cols) {
    const char *mode = n == 1 ? values[0] : NULL;
    *(int*)arg = !mode ? 0 : !strcmp(mode,"wal") ? 1 : !strcmp(mode,"delete") ? 2 : 3;
    return 0;
}

static int legacyOpen(legacy_reader *b, const char *path, int input, const char *vfs) {
    sqlite3 **db = input ? &b->src : &b->dst;
    // EXRESCODE, FULLMUTEX, NOFOLLOW and no CREATE, including test writers.
    int rc = b->open_v2(path, db, 0x2000000 | 0x10000 | 0x1000000 | (input ? 1 : 2), vfs);
    if (rc) return rc;
    char *name = NULL;
    rc = b->file_control(*db,"main",12,&name); // SQLITE_FCNTL_VFSNAME
    int ok = name && !strcmp(name, "unix");
    b->free(name);
    if (rc || !ok) return rc ? rc : -1;
    if (!input) return 0;
    rc = b->exec(*db,"PRAGMA journal_mode",legacyWAL,&b->journal,NULL);
    if (rc || b->journal != 1) return rc ? rc : -2;
    return b->exec(*db,"PRAGMA trusted_schema=OFF; PRAGMA busy_timeout=100; BEGIN; SELECT next_sequence FROM store_state WHERE id=1",NULL,NULL,NULL);
}

typedef struct legacy_cleanup { int src, dst, unload; } legacy_cleanup;
static legacy_cleanup legacyClose(legacy_reader *b) {
    legacy_cleanup rc = {0};
    if (b->src) rc.src = b->close(b->src);
    if (b->dst) rc.dst = b->close(b->dst);
    if (b->lib) rc.unload = dlclose(b->lib);
    free(b);
    return rc;
}

typedef struct {
    int kind, size;
    int64_t number;
    const void *bytes;
} legacy_value;

static int legacyPrepare(legacy_reader *b, const char *sql, sqlite3_stmt **stmt) {
    return b->prepare_v2(b->src, sql, -1, stmt, NULL);
}

static int legacyRow(legacy_reader *b, sqlite3_stmt *stmt, legacy_value *values, int count) {
    if (b->column_count(stmt) != count) return 21;
    int rc = b->step(stmt);
    if (rc != 100) return rc;
    for (int i=0; i<count; i++) {
        legacy_value *v = &values[i];
        v->kind = b->column_type(stmt,i);
        if (v->kind == 1) v->number = b->column_int64(stmt,i);
        if (v->kind == 3 || v->kind == 4) {
            v->bytes = b->column_blob(stmt,i);
            v->size = b->column_bytes(stmt,i);
            if (!v->bytes && b->extended_errcode(b->src) == 7) return 7;
        }
    }
    return rc;
}

static int legacyFinalize(legacy_reader *b, sqlite3_stmt *stmt) {
    return b->finalize(stmt);
}
