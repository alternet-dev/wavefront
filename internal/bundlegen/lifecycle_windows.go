package bundlegen

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func installNewResolution(root *os.Root, staged string) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	base := windows.Handle(dir.Fd())
	name, err := windows.NewNTUnicodeString(staged)
	if err != nil {
		return err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: base,
		ObjectName:    name,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var file windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&file, windows.DELETE|windows.SYNCHRONIZE, &attrs, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err == nil {
		defer windows.CloseHandle(file)
		// The base rename operation works on volumes without hard links.
		// Keep ReplaceIfExists false to preserve a concurrent operator save.
		rename := struct {
			ReplaceIfExists byte
			RootDirectory   windows.Handle
			FileNameLength  uint32
			FileName        [len(resolutionName) + 1]uint16
		}{RootDirectory: base, FileNameLength: uint32(2 * len(resolutionName))}
		for i := range len(resolutionName) {
			rename.FileName[i] = uint16(resolutionName[i])
		}
		err = windows.NtSetInformationFile(file, &status, (*byte)(unsafe.Pointer(&rename)),
			uint32(unsafe.Sizeof(rename)), windows.FileRenameInformation)
	}
	if ntStatus, ok := err.(windows.NTStatus); ok {
		return ntStatus.Errno()
	}
	return err
}
