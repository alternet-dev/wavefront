//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package bundle

import "errors"

func lockDirectory(_ string, edit bool) (func(), error) {
	if edit {
		return nil, errors.New("directory bundle edits are unsupported on this platform")
	}
	return func() {}, nil
}
