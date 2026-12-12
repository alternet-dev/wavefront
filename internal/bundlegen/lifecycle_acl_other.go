//go:build !linux

package bundlegen

import "os"

func readResolutionACL(_ *os.File) ([]byte, error) { return nil, nil }

func preserveResolutionACL(_ *os.File, _ []byte) error { return nil }
