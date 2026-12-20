//go:build windows

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func setBroadUsageFixtureACL(t *testing.T, path string, inherit string) {
	t.Helper()
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	grant := "(A;" + inherit + ";FA;;;"
	d, err := windows.SecurityDescriptorFromString("D:P" + grant + u.User.Sid.String() + ")" + grant + "SY)" + grant + "BA)(A;" + inherit + ";FR;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := d.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteWindowsReaderIsPrivateInPermissiveParent(t *testing.T) {
	parent := t.TempDir()
	setBroadUsageFixtureACL(t, parent, "OICI")
	dir, err := createReaderDirectory(parent)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "reader.exe")
	if err := os.WriteFile(name, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := verifyRecoveryPrivateAccess(name, false); err != nil {
		t.Fatal("reader inherited broad access", err)
	}
}

func TestSQLiteWindowsLockCreationIsPrivateInPermissiveParent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "permissive")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	setBroadUsageFixtureACL(t, dir, "OICI")
	if !errors.Is(verifyRecoveryPrivateAccess(dir, true), errRecoveryPrivacy) {
		t.Fatal("expected a directory with an inheritable Everyone grant")
	}
	path := filepath.Join(dir, "usage.db")
	handle, err := acquireUsageFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyUsageLockPrivacy(handle.file); err != nil {
		t.Fatalf("contents handle inherited the broad ACL: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := acquireUsageFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()

}

func TestSQLiteWindowsRejectsKnownHeaderWithBroadFileACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	lock := path + ".lock"
	content := []byte("\x00" + usageLockHeader)
	if err := os.WriteFile(lock, content, 0600); err != nil {
		t.Fatal(err)
	}
	setBroadUsageFixtureACL(t, lock, "")
	const aclInfo = windows.DACL_SECURITY_INFORMATION | windows.OWNER_SECURITY_INFORMATION
	desc, err := windows.GetNamedSecurityInfo(lock, windows.SE_FILE_OBJECT, aclInfo)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(verifyRecoveryPrivateDescriptor(desc, true), errRecoveryPrivacy) {
		t.Fatal("fixture has no broad file ACL")
	}
	store, err := openUsageStore(path)
	if store != nil {
		_ = store.Close()
		t.Fatal("valid lock with a broad ACL was used to open SQLite")
	}
	if !errors.Is(err, errUsageOwnerIdentity) || !errors.Is(err, errRecoveryPrivacy) {
		t.Fatalf("expected lock privacy refusal: %v", err)
	}
	actual, err := os.ReadFile(lock)
	if err != nil || !bytes.Equal(actual, content) {
		t.Fatalf("unowned read/write token contents changed: %v", err)
	}
	after, err := os.Lstat(lock)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
		t.Fatal("unowned lock identity or permission mode changed", err)
	}
	afterDesc, err := windows.GetNamedSecurityInfo(lock, windows.SE_FILE_OBJECT, aclInfo)
	if err != nil || afterDesc.String() != desc.String() {
		t.Fatal("unowned lock ACL changed", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an unowned lock enabled first open", err)
	}
}

// Keep both true aliases and distinct case-sensitive files in coverage. A
// blanket lowercased key might pass the first and would overwrite the second.
func TestSQLiteWindowsCanonicalUsagePathPreservesActualSpelling(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "MixedRouterDir")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const file = "ModelRouterUsage.sqlite"
	path := filepath.Join(dir, file)
	if err := os.WriteFile(path, []byte("synthetic identity fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	variant := filepath.Join(root, "mIXEDrOUTERdIR", "mODELrOUTERuSAGE.SQLITE")
	if _, err := os.Stat(variant); errors.Is(err, os.ErrNotExist) {
		t.Skip("fixture volume has case-sensitive lookup")
	}
	first, err := canonicalUsageLockPath(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := canonicalUsageLockPath(variant)
	if err != nil || got != first || filepath.Base(got) != file || filepath.Base(filepath.Dir(got)) != "MixedRouterDir" {
		t.Fatalf("canonical spelling mismatch: %q versus %q, %v", got, first, err)
	}
	t.Run("no-new-short-name-alias", func(t *testing.T) {
		p, err := windows.UTF16PtrFromString(path)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]uint16, 32768)
		n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf)))
		if err != nil || n == 0 || n >= uint32(len(buf)) {
			t.Skip("temp volume did not provide a native 8.3 name")
		}
		short := windows.UTF16ToString(buf[:n])
		if strings.EqualFold(filepath.Base(short), file) {
			t.Skip("temp volume has 8.3 names disabled")
		}
		if _, err := canonicalUsageLockPath(short); !errors.Is(err, errUsageOwnerIdentity) {
			t.Fatalf("8.3 final component escaped canonical identity check: %v", err)
		}
	})
}

func TestSQLiteWindowsMissingPrimaryCanonicalizesDurableArtifactSpelling(t *testing.T) {
	parent := t.TempDir()
	gateName := filepath.Join(parent, "UsageGateSpelling.db")
	gate, err := acquireUsageFileLock(gateName)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
	variant := filepath.Join(parent, "usagegatespelling.DB")
	if _, err := os.Stat(variant + usageLockSuffix); errors.Is(err, os.ErrNotExist) {
		t.Skip("fixture volume has case-sensitive lookup")
	}
	want := filepath.Base(gateName)
	canonical, err := canonicalUsageLockPath(variant)
	if err != nil || filepath.Base(canonical) != want {
		t.Fatalf("missing primary lost stable gate spelling: %q, %v", canonical, err)
	}
	markerName := filepath.Join(parent, "usAGeGateSpELling.db")
	if err := os.WriteFile(recoveryMarkerName(markerName), []byte("synthetic marker naming fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	canonical, err = canonicalUsageLockPath(variant)
	if err != nil || filepath.Base(canonical) != filepath.Base(markerName) {
		t.Fatalf("missing primary lost durable marker spelling: %q, %v", canonical, err)
	}
	if _, err := os.Stat(gateName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canonicalization created a database: %v", err)
	}
}

func TestSQLiteWindowsCanonicalUsagePathKeepsCaseSensitiveSiblings(t *testing.T) {
	dir := t.TempDir()
	p, err := usageWindowsFilename(dir)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_ALL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	flags := uint32(windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR)
	setErr := windows.SetFileInformationByHandle(h, windows.FileCaseSensitiveInfo, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
	if err := windows.CloseHandle(h); err != nil {
		t.Fatal(err)
	}
	if setErr != nil {
		switch {
		case errors.Is(setErr, windows.ERROR_NOT_SUPPORTED), errors.Is(setErr, windows.ERROR_INVALID_PARAMETER),
			errors.Is(setErr, windows.ERROR_INVALID_FUNCTION), errors.Is(setErr, windows.ERROR_ACCESS_DENIED), errors.Is(setErr, windows.ERROR_PRIVILEGE_NOT_HELD):
			t.Skipf("case-sensitive NTFS temp fixture unavailable: %v", setErr)
		default:
			t.Fatal(setErr)
		}
	}
	var canon []string
	for _, name := range []string{"router-usage.db", "Router-Usage.DB"} {
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		got, err := canonicalUsageLockPath(path)
		if err != nil || filepath.Base(got) != name {
			t.Fatalf("physical case-sensitive name %q resolved to %q: %v", name, got, err)
		}
		canon = append(canon, got)
	}
	if canon[0] == canon[1] {
		t.Fatal("distinct Windows files collapsed to one registry key")
	}
}
