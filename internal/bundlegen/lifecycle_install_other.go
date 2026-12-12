//go:build !darwin && !linux && !windows

package bundlegen

import "os"

func installNewResolution(root *os.Root, staged string) error {
	return root.Link(staged, resolutionName)
}
