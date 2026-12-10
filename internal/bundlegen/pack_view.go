package bundlegen

import (
	"fmt"

	"github.com/alternet-dev/wavefront/internal/bundle"
)

type packView struct {
	resolution  []byte
	replacement *bundle.PendingReplacement
}

func readPackView(dir string, write func(packView) error) error {
	return bundle.ReadDirectory(dir, func() error {
		removal, err := bundle.PendingDirectoryRemoval(dir)
		if err != nil {
			return fmt.Errorf("read staged removal: %w", err)
		}
		replacement, err := bundle.PendingDirectoryReplacement(dir)
		if err != nil {
			return fmt.Errorf("read staged replacement: %w", err)
		}
		var view packView
		if removal != nil {
			view.resolution = removal.Resolution
		}
		if replacement != nil && !replacement.Published {
			view.replacement = replacement
		}
		return write(view)
	})
}
