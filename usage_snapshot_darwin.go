//go:build darwin && cgo

package main

/*
#include <libproc.h>
#include <unistd.h>
#include <stdint.h>

static int legacyMappedFile(uintptr_t addr, uint64_t dev, uint64_t ino) {
    struct proc_regionwithpathinfo r;
    int n = proc_pidinfo(getpid(), PROC_PIDREGIONPATHINFO, addr, &r, sizeof(r));
    return n == sizeof(r) && r.prp_prinfo.pri_address == addr &&
        (uint32_t)r.prp_vip.vip_vi.vi_stat.vst_dev == dev && r.prp_vip.vip_vi.vi_stat.vst_ino == ino;
}
*/
import "C"
import (
	"os"
	"syscall"
)

func (image legacyImage) mappedFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && C.legacyMappedFile(C.uintptr_t(image.base), C.uint64_t(uint32(stat.Dev)), C.uint64_t(stat.Ino)) != 0
}
