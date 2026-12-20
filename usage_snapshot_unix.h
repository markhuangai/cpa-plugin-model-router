#pragma once
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

// Public signatures from the pinned SQLite header. Keep every object and call in one engine.
typedef struct sqlite3 sqlite3;
typedef struct sqlite3_backup sqlite3_backup;
typedef struct legacy_backup {
    void *lib;
    sqlite3 *src, *dst;
    sqlite3_backup *copy;
    const char *(*sourceid)(void);
    int (*threadsafe)(void);
    int (*open_v2)(const char*,sqlite3**,int,const char*);
    int (*exec)(sqlite3*,const char*,int(*)(void*,int,char**,char**),void*,char**);
    int (*file_control)(sqlite3*,const char*,int,void*);
    void (*free)(void*);
    int (*close)(sqlite3*);
    int (*extended_errcode)(sqlite3*);
    int vfs, journal, step_rc;
    sqlite3_backup *(*backup_init)(sqlite3*,const char*,sqlite3*,const char*);
    int (*backup_step)(sqlite3_backup*,int);
    int (*backup_finish)(sqlite3_backup*);
} legacy_backup;

static void *legacySymbol(void *lib, uintptr_t base, const char *name) {
    void *fn = dlsym(lib, name);
    Dl_info info;
    if (!fn || !dladdr(fn, &info) || (uintptr_t)info.dli_fbase != base) return NULL;
    return fn;
}

static int bindLegacy(legacy_backup *b, const char *path, uintptr_t base, const char *source, int threadMode) {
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
    LEGACY_BIND(backup_init);
    LEGACY_BIND(backup_step);
    LEGACY_BIND(backup_finish);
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

static int legacyOpen(legacy_backup *b, const char *path, int input, const char *vfs) {
    sqlite3 **db = input ? &b->src : &b->dst;
    // EXRESCODE, FULLMUTEX, NOFOLLOW and no CREATE, even for the reserved private destination.
    int rc = b->open_v2(path, db, 0x2000000 | 0x10000 | 0x1000000 | (input ? 1 : 2), vfs);
    if (rc) return rc;
    char *name = NULL;
    rc = b->file_control(*db,"main",12,&name); // SQLITE_FCNTL_VFSNAME
    int ok = name && !strcmp(name, "unix");
    b->vfs = ok ? 1 : -1;
    b->free(name);
    if (rc || !ok) return rc ? rc : -1;
    if (!input) return 0;
    rc = b->exec(*db,"PRAGMA journal_mode",legacyWAL,&b->journal,NULL);
    if (rc || b->journal != 1) return rc ? rc : -2;
    return b->exec(*db,"BEGIN; SELECT next_sequence FROM store_state WHERE id=1",NULL,NULL,NULL);
}

static int legacyLimit(legacy_backup *b, const char *sql) {
    return b->exec(b->dst,sql,NULL,NULL,NULL);
}

static int legacyBegin(legacy_backup *b) {
    b->copy = b->backup_init(b->dst,"main",b->src,"main");
    if (b->copy) return 0;
    int rc = b->extended_errcode(b->dst);
    return rc ? rc : 1;
}

static int legacyStep(legacy_backup *b) {
    b->step_rc = b->backup_step(b->copy, 128);
    return b->step_rc;
}

typedef struct legacy_cleanup { int finish, src, dst, unload; } legacy_cleanup;
static legacy_cleanup legacyClose(legacy_backup *b) {
    legacy_cleanup rc = {0};
    if (b->copy) rc.finish = b->backup_finish(b->copy);
    if (b->src) rc.src = b->close(b->src);
    if (b->dst) rc.dst = b->close(b->dst);
    if (b->lib) rc.unload = dlclose(b->lib);
    free(b);
    return rc;
}
