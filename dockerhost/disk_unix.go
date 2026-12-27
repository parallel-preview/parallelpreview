//go:build unix

package dockerhost

import (
	"os"
	"syscall"
)

func diskInfo(dir string) DiskInfo {
	_ = os.MkdirAll(dir, 0o700)
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return DiskInfo{}
	}
	bs := int64(st.Bsize)
	return DiskInfo{FreeBytes: int64(st.Bavail) * bs, TotalBytes: int64(st.Blocks) * bs}
}
