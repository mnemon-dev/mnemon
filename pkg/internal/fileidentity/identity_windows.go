package fileidentity

import (
	"os"
	"syscall"
)

// FileInfo.Sys on Windows has timestamps but no file index. Open for metadata
// only, allowing other processes to keep writing, renaming and rotating logs.
func Inode(path string, _ os.FileInfo) int64 {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	share := uint32(syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE)
	h, err := syscall.CreateFile(name, 0, share, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	var info syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(h, &info) != nil {
		return 0
	}
	return int64(uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow))
}
