//go:build windows

package main

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Go's Unix permission bits do not restrict a Windows ACL. Use an atomic
// protected DACL to create the directory, with inheritance only for this
// process user, LocalSystem, and built-in administrators.
func recoveryPrivateDescriptor(directory bool) (*windows.SECURITY_DESCRIPTOR, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	flags := ""
	if directory {
		flags = "OICI"
	}
	grant := "(A;" + flags + ";FA;;;"
	return windows.SecurityDescriptorFromString("D:P" + grant + u.User.Sid.String() + ")" + grant + "SY)" + grant + "BA)")
}

func createRecoveryDirectory(path string) error {
	sd, err := recoveryPrivateDescriptor(true)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	var sa windows.SecurityAttributes
	sa.Length = uint32(unsafe.Sizeof(sa))
	sa.SecurityDescriptor = sd
	if err = windows.CreateDirectory(p, &sa); err != nil {
		return &os.PathError{Op: "create private recovery directory", Path: path, Err: err}
	}
	return nil
}

func restrictNewRecoveryMarker(path string) error {
	sd, err := recoveryPrivateDescriptor(false)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

func verifyRecoveryPrivateAccess(path string, directory bool) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return errors.Join(errRecoveryPrivacy, err)
	}
	return verifyRecoveryPrivateDescriptor(sd, directory)
}

func verifyRecoveryPrivateDescriptor(sd *windows.SECURITY_DESCRIPTOR, requireProtected bool) error {
	fail := func(err error) error {
		return errors.Join(errRecoveryPrivacy, err)
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fail(err)
	}
	allowed := func(s *windows.SID) bool {
		if s == nil || !s.IsValid() {
			return false
		}
		v := s.String()
		return v == u.User.Sid.String() || v == "S-1-5-18" || v == "S-1-5-32-544"
	}
	owner, _, err := sd.Owner()
	if err != nil || !allowed(owner) {
		return fail(err)
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PRESENT == 0 || requireProtected && control&windows.SE_DACL_PROTECTED == 0 {
		return fail(err)
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount == 0 {
		return fail(err)
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err = windows.GetAce(acl, i, &ace); err != nil {
			return fail(err)
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !allowed((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
			return fail(nil)
		}
	}
	return nil
}
