/* A test-owned native ABI host, not CPA. It never dispatches to any provider. */
#define _POSIX_C_SOURCE 200809L
#include <dlfcn.h>
#include <errno.h>
#include <stdbool.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>
#include "model-router.h"

typedef struct {
    const char *mode;
    atomic_bool gate_taken;
    atomic_bool unexpected;
} storage_host;

static bool contains(const uint8_t *input, size_t len, const char *needle) {
    size_t n = strlen(needle);
    if (input == NULL || n > len) return false;
    for (size_t i = 0; i <= len - n; i++) {
        if (memcmp(input + i, needle, n) == 0) return true;
    }
    return false;
}

static void emit(const char *kind, const void *data, size_t len) {
    flockfile(stdout);
    fputs(kind, stdout);
    if (len != 0) (void)fwrite(data, 1, len, stdout);
    fputc('\n', stdout);
    fflush(stdout);
    funlockfile(stdout);
}

static int reply(cliproxy_buffer *out, const char *json) {
    if (out == NULL) return 1;
    out->len = strlen(json);
    out->ptr = malloc(out->len);
    if (out->ptr == NULL) {
        out->len = 0;
        return 1;
    }
    memcpy(out->ptr, json, out->len);
    return 0;
}

static bool await_parent_release(const char *entered_name, const char *release_name, int polls) {
    FILE *entered = fopen(entered_name, "wx");
    if (entered == NULL || fclose(entered) != 0) return false;
    const struct timespec poll = {0, 10 * 1000 * 1000};
    for (int i = 0; i < polls; i++) {
        if (access(release_name, F_OK) == 0) return true;
        if (errno != ENOENT) return false;
        (void)nanosleep(&poll, NULL);
    }
    return false;
}

static int host_call(void *ctx, const char *method, const uint8_t *raw, size_t len, cliproxy_buffer *out) {
    storage_host *host = ctx;
    if (method == NULL || strcmp(method, "host.log") != 0 || len > 32 * 1024) {
        atomic_store(&host->unexpected, true);
        return 1;
    }
    emit("owned-host.log ", raw, len);
    if (strcmp(host->mode, "reject-log") == 0 && contains(raw, len, "model_router.storage.open ") &&
        contains(raw, len, "\"outcome\":\"blocked\"") && contains(raw, len, "\"cause\":\"critical_state\"")) {
        emit("owned-host.log-refused", NULL, 0);
        return reply(out, "{\"ok\":false,\"error\":{\"code\":\"fixture_log_refused\",\"message\":\"NATIVE_STANDALONE_RAW_CALLBACK_SENTINEL\"}}");
    }
    const bool stall = strcmp(host->mode, "prune-stall") == 0;
    if ((stall || strcmp(host->mode, "prune-lock") == 0) && contains(raw, len, "model_router.storage.prune ") &&
        contains(raw, len, "\"outcome\":\"started\"") && !atomic_exchange(&host->gate_taken, true)) {
        if (!await_parent_release("owned-prune-entered", "owned-prune-continue", stall ? 5200 : 1000)) {
            atomic_store(&host->unexpected, true);
            return 1;
        }
    }
    if (strcmp(host->mode, "recovery-stall") == 0 && contains(raw, len, "model_router.storage.recovery ") &&
        contains(raw, len, "\"outcome\":\"table_checked\"") && contains(raw, len, "\"table\":\"requests\"") &&
        contains(raw, len, "\"phase\":\"copy_history\"") && !atomic_exchange(&host->gate_taken, true)) {
        if (!await_parent_release("owned-recovery-entered", "owned-recovery-continue", 8200)) {
            atomic_store(&host->unexpected, true);
            return 1;
        }
    }
    return reply(out, "{\"ok\":true,\"result\":{}}");
}

static void host_free(void *raw, size_t len) {
    (void)len;
    free(raw);
}

int main(int argc, char **argv) {
    if (argc != 3 || (strcmp(argv[2], "reject-log") != 0 &&
        strcmp(argv[2], "prune-lock") != 0 && strcmp(argv[2], "prune-stall") != 0 &&
        strcmp(argv[2], "recovery-stall") != 0)) return 2;
    uint8_t request[8192];
    size_t len = fread(request, 1, sizeof(request), stdin);
    if (len == 0 || len == sizeof(request) || ferror(stdin)) return 3;
    void *lib = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
    if (lib == NULL) return 4;
    typedef int (*init_fn)(cliproxy_host_api *, cliproxy_plugin_api *);
    init_fn init = (init_fn)dlsym(lib, "cliproxy_plugin_init");
    storage_host state = {.mode = argv[2], .gate_taken = false, .unexpected = false};
    cliproxy_host_api host = {.abi_version = 1, .host_ctx = &state, .call = host_call, .free_buffer = host_free};
    cliproxy_plugin_api plugin = {0};
    if (init == NULL || init(&host, &plugin) != 0 || plugin.abi_version != host.abi_version ||
        plugin.call == NULL || plugin.free_buffer == NULL || plugin.shutdown == NULL) return 5;
    cliproxy_buffer response = {0};
    int status = plugin.call("plugin.register", request, len, &response);
    if (response.ptr != NULL) {
        emit("owned-register ", response.ptr, response.len);
        plugin.free_buffer(response.ptr, response.len);
    }
    plugin.shutdown();
    /* Go's library lives until child exit; do not dlclose it. */
    if (atomic_load(&state.unexpected)) return 6;
    return status;
}
