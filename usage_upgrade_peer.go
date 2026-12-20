//go:build cgo && (linux || darwin || windows)

package main

/*
#define _GNU_SOURCE
#include <stdint.h>
#include <stdlib.h>
#ifdef _WIN32
#include <windows.h>
#else
#include <dlfcn.h>
#endif

// Only an updated peer can attest that it has drained and released storage.
static int peerStorageReleased(const char *path,uintptr_t base) {
    typedef int (*released_fn)(void);
#ifdef _WIN32
    HMODULE lib;
    if (!GetModuleHandleExW(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS,(LPCWSTR)base,&lib)) return 0;
    released_fn released=(released_fn)GetProcAddress(lib,"ModelRouterStorageReleasedV1");
    HMODULE origin;
    int ok=(uintptr_t)lib==base && released &&
        GetModuleHandleExW(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS|GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,(LPCWSTR)released,&origin) &&
        origin==lib && released()==1;
    return FreeLibrary(lib) && ok;
#else
    void *lib=dlopen(path,RTLD_NOLOAD|RTLD_NOW|RTLD_LOCAL);
    if (!lib) return 0;
    released_fn released=(released_fn)dlsym(lib,"ModelRouterStorageReleasedV1");
    Dl_info origin;
    int ok=released && dladdr((void*)released,&origin) && (uintptr_t)origin.dli_fbase==base && released()==1;
    return dlclose(lib)==0 && ok;
#endif
}
*/
import "C"
import "unsafe"

// Count all peers for admission, but only unreleased images can still own storage.
func storagePeers() (owners []legacyImage, peers int, err error) {
	image, err := residentRouterImage(0)
	if err == errLegacyOwner && image.peers == 0 {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	peers = image.peers
	seen := make(map[uintptr]bool)
	for i := 0; i < peers; i++ {
		if i > 0 {
			image, err = residentRouterImage(i)
		}
		if err != nil || image.peers != peers || seen[image.base] {
			return nil, 0, errLegacyOwner
		}
		seen[image.base] = true
		if !image.storageReleased() {
			owners = append(owners, image)
		}
	}
	return owners, peers, nil
}

func (image legacyImage) storageReleased() bool {
	if image.base == 0 || image.path == "" {
		return false
	}
	path := C.CString(image.path)
	defer C.free(unsafe.Pointer(path))
	return C.peerStorageReleased(path, C.uintptr_t(image.base)) == 1
}
