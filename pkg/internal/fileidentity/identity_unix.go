//go:build !windows

package fileidentity

import (
	"os"
	"syscall"
)

func Inode(_ string, fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int64(st.Ino)
	}
	return 0
}
