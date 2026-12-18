//go:build !linux && !darwin && !windows

package main

import "errors"

func renameLegacyNoReplace(_, _ string) error { return errors.ErrUnsupported }
