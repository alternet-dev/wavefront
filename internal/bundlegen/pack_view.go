package bundlegen

import (
	"os"

	"github.com/alternet-dev/wavefront/internal/bundle"
)

type packView struct {
	resolution  []byte
	replacement *bundle.PendingReplacement
}

func readPackView(root *os.Root, write func(packView) error) error {
	return bundle.ReadDirectorySnapshot(root, func(resolution []byte, replacement *bundle.PendingReplacement) error {
		return write(packView{resolution: resolution, replacement: replacement})
	})
}
