package bundlegen

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const resolutionACLAttribute = "system.posix_acl_access"

func readResolutionACL(file *os.File) ([]byte, error) {
	fd := int(file.Fd())
	size, err := unix.Fgetxattr(fd, resolutionACLAttribute, nil)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	acl := make([]byte, size)
	n, err := unix.Fgetxattr(fd, resolutionACLAttribute, acl)
	if err != nil {
		return nil, err
	}
	return acl[:n], nil
}

func preserveResolutionACL(file *os.File, acl []byte) error {
	fd := int(file.Fd())
	if len(acl) != 0 {
		// The group mode bits are the ACL mask. The ACL restores the
		// owning group's actual permissions and the named entries.
		return unix.Fsetxattr(fd, resolutionACLAttribute, acl, 0)
	}
	// Staging may have inherited an access ACL even if the original had none.
	err := unix.Fremovexattr(fd, resolutionACLAttribute)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil
	}
	return err
}
