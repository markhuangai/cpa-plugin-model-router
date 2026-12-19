//go:build !windows

package main

import "os"

func createRecoveryDirectory(path string) error { return os.Mkdir(path, 0700) }

// On Unix a 0700 directory enforces traversal privacy; callers additionally
// check mode bits on the directory and chmod archived data to 0600.
func verifyRecoveryPrivateAccess(_ string, _ bool) error { return nil }
func restrictNewRecoveryMarker(_ string) error           { return nil }
