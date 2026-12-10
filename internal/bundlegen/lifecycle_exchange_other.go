//go:build !darwin && !linux

package bundlegen

import "errors"

func exchangeLayers(_, _ string) error {
	return errors.New("atomic directory exchange is unsupported on this platform")
}
