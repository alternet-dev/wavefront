//go:build !darwin && !linux

package bundlegen

import (
	"errors"
	"os"
)

func exchangeLayers(_ *os.Root, _, _ string) error {
	return errors.New("atomic directory exchange is unsupported on this platform")
}

func installNewResolution(root *os.Root, staged string) error {
	return root.Link(staged, resolutionName)
}
