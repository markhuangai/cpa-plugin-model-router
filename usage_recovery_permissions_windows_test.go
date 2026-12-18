//go:build windows

package main

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestSQLiteRecoveryWindowsQuarantineACL(t *testing.T) {
	for _, broad := range []bool{false, true} {
		name := "private-source-quarantines"
		if broad {
			name = "broad-source-blocks"
		}
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "win-acl-fixture")
			if err := createRecoveryDirectory(dir); err != nil {
				t.Fatal(err)
			}
			if err := verifyRecoveryPrivateAccess(dir, true); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "usage.sqlite")
			db := recoveryFixtureNew(t, path, true)
			recoveryFixtureTx(t, db, func(tx *sql.Tx) {
				r := recoveryFixtureRecord(4, recoveryFixtureNow)
				recoveryFixturePut(t, tx, r)
				recoveryFixtureExec(t, tx, "UPDATE store_state SET next_sequence=4")
				recoveryFixtureExec(t, tx, "UPDATE requests SET payload='invalid synthetic row'")
			})
			recoveryFixtureClose(t, db)
			if broad {
				u, err := windows.GetCurrentProcessToken().GetTokenUser()
				if err != nil {
					t.Fatal(err)
				}
				sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + u.User.Sid.String() + ")(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;WD)")
				if err != nil {
					t.Fatal(err)
				}
				acl, _, err := sd.DACL()
				if err != nil {
					t.Fatal(err)
				}
				if err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
					t.Fatal(err)
				}
				if !errors.Is(verifyRecoveryPrivateAccess(path, false), errRecoveryPrivacy) {
					t.Fatal("did not observe the deliberately broad file DACL")
				}
			}
			original := recoveryFixtureFile(t, path)
			db, err := openVerifiedUsageDatabase(path, recoveryFixtureNow, nil)
			if broad {
				if db != nil {
					recoveryFixtureClose(t, db)
					t.Fatal("served store with an unverified backup ACL")
				}
				if !errors.Is(err, errRecoveryPrivacy) || !bytes.Equal(original, recoveryFixtureFile(t, path)) || len(recoveryFixtureArchives(t, path)) != 0 {
					t.Fatalf("did not preserve the public source set before any private archival link: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			recoveryFixtureClose(t, db)
			archive := recoveryFixtureOnlyArchive(t, path, original)
			q := filepath.Dir(archive)
			for _, entry := range []string{archive, filepath.Join(q, "verified.json")} {
				if err = verifyRecoveryPrivateAccess(entry, false); err != nil {
					t.Fatal(err)
				}
			}
			if err = verifyRecoveryPrivateAccess(q, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}
