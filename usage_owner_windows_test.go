//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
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
