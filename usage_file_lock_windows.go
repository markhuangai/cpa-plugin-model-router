//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func createUsageLockFile(path string) (*os.File, error) {
	desc, err := recoveryPrivateDescriptor(false)
	if err != nil {
		return nil, errors.Join(errUsageOwnerIdentity, err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: desc}
	sa.Length = uint32(unsafe.Sizeof(sa))
	// CREATE_NEW applies the protected ACL atomically. It may not be safe to
	// first create through os.OpenFile and rewrite permissions afterwards.
	return openUsageLockWindows(path, windows.CREATE_NEW, &sa)
}

func openUsageLockFile(path string) (*os.File, error) {
	return openUsageLockWindows(path, windows.OPEN_EXISTING, nil)
}

// The caller resolves symlinks in the parent before canonicalizing. Use
// the spelling of the opened filesystem objects, not strings.ToLower: a
// case-sensitive NTFS directory can contain two distinct databases.
func canonicalUsageLockPath(path string) (string, error) {
	parent, err := physicalUsageWindowsPath(filepath.Dir(path), true, false)
	if err != nil {
		return "", err
	}
	leaf := filepath.Base(path)
	base := filepath.Join(parent, leaf)
	// During a durable swap the primary may legitimately be absent. Preserve
	// the basename of the active marker (otherwise the stable gate/lock) so
	// a case alias cannot miss a case-sensitive archive-prefix comparison.
	markerSuffix := strings.TrimPrefix(recoveryMarkerName(base), base)
	for _, suffix := range []string{"", markerSuffix, usageOpenGateSuffix, usageLockSuffix} {
		actual, err := physicalUsageWindowsPath(base+suffix, false, suffix != "")
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			continue
		}
		if err != nil {
			return "", err
		}
		name := filepath.Base(actual)
		if filepath.Dir(actual) != parent || !strings.EqualFold(name, leaf+suffix) || !strings.HasSuffix(name, suffix) {
			// The comparison rejects a last-component 8.3 alias; it
			// never manufactures a case-folded lookup or returned path.
			return "", errUsageOwnerIdentity
		}
		return filepath.Join(parent, strings.TrimSuffix(name, suffix)), nil
	}
	// Nothing exists to establish the last component's case.
	return base, nil
}

func physicalUsageWindowsPath(path string, directory, singleLink bool) (_ string, retErr error) {
	p, err := usageWindowsFilename(path)
	if err != nil {
		return "", err
	}
	// Metadata only. Do not follow a final reparse point or restrict normal
	// writer/delete sharing of the database while obtaining its name.
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return "", &os.PathError{Op: "identify usage storage path", Path: path, Err: err}
	}
	defer func() { retErr = errors.Join(retErr, windows.CloseHandle(h)) }()
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &data); err != nil {
		return "", err
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(data.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory ||
		singleLink && data.NumberOfLinks != 1 {
		return "", errUsageOwnerIdentity
	}
	// Do not decide whether a multiply linked primary is an authorized
	// interrupted recovery here; that check is already made under the gate.
	return usageWindowsFinalName(h)
}

func usageWindowsFinalName(h windows.Handle) (string, error) {
	const normalizedDOSName = 0 // FILE_NAME_NORMALIZED | VOLUME_NAME_DOS
	var small [260]uint16
	buf := small[:]
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), normalizedDOSName)
	if err == nil && n >= uint32(len(buf)) && n < 32768 {
		buf = make([]uint16, n+1)
		n, err = windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), normalizedDOSName)
	}
	if err != nil {
		return "", err
	}
	if n == 0 || n >= uint32(len(buf)) {
		return "", errUsageOwnerIdentity
	}
	// The existing SQLite URI builder takes a DOS drive or UNC name, not
	// the extended Win32 device prefix used by CreateFile.
	name := windows.UTF16ToString(buf[:n])
	switch {
	case strings.HasPrefix(name, `\\?\UNC\`):
		name = `\\` + strings.TrimPrefix(name, `\\?\UNC\`)
	case strings.HasPrefix(name, `\\?\`):
		name = strings.TrimPrefix(name, `\\?\`)
		if len(name) < 3 || name[1] != ':' || name[2] != '\\' {
			return "", errUsageOwnerIdentity
		}
	default:
		return "", errUsageOwnerIdentity
	}
	if !filepath.IsAbs(name) {
		return "", errUsageOwnerIdentity
	}
	return filepath.Clean(name), nil
}

func usageWindowsFilename(path string) (*uint16, error) {
	name, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// CreateFile needs the extended form for a long Win32 path. The store
	// owner has already resolved and cleaned the parent directory.
	switch {
	case strings.HasPrefix(name, `\\?\`):
	case strings.HasPrefix(name, `\\.\`):
		return nil, errUsageOwnerIdentity
	case strings.HasPrefix(name, `\\`):
		name = `\\?\UNC\` + name[2:]
	default:
		name = `\\?\` + name
	}
	return windows.UTF16PtrFromString(name)
}

func openUsageLockWindows(path string, disposition uint32, sa *windows.SecurityAttributes) (*os.File, error) {
	p, err := usageWindowsFilename(path)
	if err != nil {
		return nil, err
	}
	// Do not follow a last-component reparse point. Refuse concurrent rename
	// or deletion while this contents handle is participating in ownership.
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, sa, disposition, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open private usage lock", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

func verifyUsageLockPrivacy(f *os.File) error {
	handle := windows.Handle(f.Fd())
	if n, err := usageFileLinks(f); err != nil || n != 1 {
		return errors.Join(errUsageOwnerIdentity, err)
	}
	desc, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	runtime.KeepAlive(f)
	if err != nil {
		return errors.Join(errUsageOwnerIdentity, err)
	}
	// Unlike recovery archives, locks must be explicitly protected against
	// future inheritance: the configured parent can have a broader ACL.
	if err := verifyRecoveryPrivateDescriptor(desc, true); err != nil {
		return errors.Join(errUsageOwnerIdentity, err)
	}
	return nil
}
