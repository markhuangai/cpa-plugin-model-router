//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestSQLiteOwnerWindowsRejectsAmbiguousFileNames(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"usage.db:stream", "usage.db. ", "usage.db."} {
		if _, err := canonicalUsagePath(filepath.Join(root, name)); !errors.Is(err, errUsageOwnerIdentity) {
			t.Fatalf("accepted ambiguous Windows basename %q: %v", name, err)
		}
	}
	path := filepath.Join(root, "sqlite-usage-long-filename.test.db")
	if err := os.WriteFile(path, []byte("private synthetic identity fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := usageFileIdentity(path); err != nil {
		t.Fatalf("ordinary long path rejected: %v", err)
	}
	long, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	var buf [32768]uint16
	n, err := windows.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		t.Skip("temporary volume did not supply a native short filename")
	}
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(filepath.Base(short), filepath.Base(path)) {
		t.Skip("8.3 names are disabled for this tempfile")
	}
	if original, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if alias, err := os.Stat(short); err != nil || !os.SameFile(original, alias) {
		t.Fatalf("Windows short name does not refer to the original: %v", err)
	}
	if _, err := usageFileIdentity(short); !errors.Is(err, errUsageOwnerIdentity) {
		t.Fatalf("short alias escaped handle identity validation: %v", err)
	}
}

func TestSQLiteOwnerWindowsRejectsAmbiguousDataPathBeforeSetup(t *testing.T) {
	root := t.TempDir()
	missingParent := filepath.Join(root, "not-created")
	for _, name := range []string{"usage.db:stream", "usage.db. ", "usage.db."} {
		path := filepath.Join(missingParent, name)
		if _, err := canonicalUsagePath(path); !errors.Is(err, errUsageOwnerIdentity) {
			t.Fatalf("expected an owner identity error for %q, got %v", name, err)
		}
		raw := []byte("data_path: " + strconv.Quote(path) + "\n")
		if _, err := decodeRouterConfig(raw); !errors.Is(err, errUsageOwnerIdentity) {
			t.Fatalf("configured basename %q was not rejected: %v", name, err)
		}
	}
	if _, err := os.Stat(missingParent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the parent to remain absent: %v", err)
	}

	legal := filepath.Join(root, "ordinary folder", "Usage Data.sqlite")
	cfg, err := decodeRouterConfig([]byte("data_path: " + strconv.Quote(legal) + "\n"))
	if err != nil || cfg.DataPath != legal {
		t.Fatalf("valid Windows path with spaces changed: %q, %v", cfg.DataPath, err)
	}
}
