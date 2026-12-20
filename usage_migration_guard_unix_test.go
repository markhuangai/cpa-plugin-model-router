//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLegacyMarkerRefusesFIFOWithoutWriter(t *testing.T) {
	name := filepath.Join(t.TempDir(), "usage.db.migration-v1.json")
	if err := syscall.Mkfifo(name, 0600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := readMigrationMarker(name)
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, errRecoveryIdentity) {
			t.Fatalf("unexpected FIFO admission result: %v", err)
		}
	case <-time.After(3 * time.Second):
		if f, err := os.OpenFile(name, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		t.Fatal("marker read blocked waiting for a FIFO writer")
	}
}
