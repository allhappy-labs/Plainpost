//go:build !darwin && !linux

package backup

import "errors"

func publishNoReplace(_, _ string) error { return errors.New("atomic no-replace rename unsupported") }
