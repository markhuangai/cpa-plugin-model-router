//go:build integration && cgo && (linux || darwin || windows)

package main

/*
#include <stdint.h>
#include <stdlib.h>
#ifdef _WIN32
#include <windows.h>
static void *loadFixture(char *path) {
    wchar_t name[32768];
    if (!MultiByteToWideChar(CP_UTF8,MB_ERR_INVALID_CHARS,path,-1,name,32768)) return NULL;
    return LoadLibraryW(name);
}
#define lookupFixture(handle,name) GetProcAddress((HMODULE)handle,name)
#else
#include <dlfcn.h>
static void *loadFixture(char *path) { return dlopen(path, RTLD_LOCAL | RTLD_NOW); }
#define lookupFixture(handle,name) dlsym(handle,name)
#endif

typedef struct { uint8_t *ptr; size_t len; } fixture_buffer;

static int fixtureRPC(void *handle,char *method,uint8_t *data,size_t len,fixture_buffer *out){
    typedef int (*call_fn)(char*,uint8_t*,size_t,fixture_buffer*);
    call_fn call = (call_fn)lookupFixture(handle,"ModelRouterPluginCall");
    if(!call || !lookupFixture(handle,"ModelRouterPluginFree")) return -1;
    return call(method,data,len,out);
}

static void freeFixtureResponse(void *handle,fixture_buffer *out){
    typedef void (*free_fn)(void*,size_t);
    ((free_fn)lookupFixture(handle,"ModelRouterPluginFree"))(out->ptr,out->len);
}

static int shutdownFixture(void *handle){
    typedef void (*shutdown_fn)(void);
    shutdown_fn shutdown = (shutdown_fn)lookupFixture(handle,"ModelRouterPluginShutdown");
    if(!shutdown) return -1;
    shutdown();
    return 0;
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"unsafe"
)

type legacyFixture struct{ handle unsafe.Pointer }

func loadLegacyFixture(path string) (legacyFixture, error) {
	p := C.CString(path)
	defer C.free(unsafe.Pointer(p))
	h := C.loadFixture(p)
	if h == nil {
		return legacyFixture{}, errors.New("cannot load native fixture")
	}
	return legacyFixture{h}, nil
}

func (f legacyFixture) call(method string, input any) error {
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	name := C.CString(method)
	defer C.free(unsafe.Pointer(name))
	var out C.fixture_buffer
	if C.fixtureRPC(f.handle, name, (*C.uint8_t)(&raw[0]), C.size_t(len(raw)), &out) != 0 || out.ptr == nil {
		return errors.New("native fixture call failed")
	}
	defer C.freeFixtureResponse(f.handle, &out)
	var result abiEnvelope
	if err = json.Unmarshal(C.GoBytes(unsafe.Pointer(out.ptr), C.int(out.len)), &result); err != nil {
		return err
	}
	if !result.OK {
		return errors.New("native fixture rejected " + method)
	}
	return nil
}

func (f legacyFixture) shutdown() error {
	if C.shutdownFixture(f.handle) != 0 {
		return errors.New("missing shutdown export")
	}
	return nil
}
