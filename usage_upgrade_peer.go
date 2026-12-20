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

func residentLegacyImage() (legacyImage, error) {
	image, err := residentRouterImage(0)
	if err != nil {
		return image, err
	}
	if image.peers != 1 {
		return legacyImage{peers: image.peers}, errLegacyOwner
	}
	return image, nil
}

func allStorageReleased(first legacyImage) bool {
	owner, err := storageOwner(first)
	return err == nil && owner.base == 0
}

func storageOwner(first legacyImage) (legacyImage, error) {
	var owner legacyImage
	if first.peers < 1 {
		return owner, errLegacyOwner
	}
	seen := make(map[uintptr]bool)
	for i := 0; i < first.peers; i++ {
		image, err := residentRouterImage(i)
		if err != nil || image.peers != first.peers || seen[image.base] {
			return legacyImage{}, errLegacyOwner
		}
		seen[image.base] = true
		if !image.storageReleased() {
			if owner.base != 0 {
				return legacyImage{}, errLegacyOwner
			}
			owner = image
		}
	}
	return owner, nil
}

func (image legacyImage) storageReleased() bool {
	if image.base == 0 || image.path == "" {
		return false
	}
	path := C.CString(image.path)
	defer C.free(unsafe.Pointer(path))
	return C.peerStorageReleased(path, C.uintptr_t(image.base)) == 1
}
