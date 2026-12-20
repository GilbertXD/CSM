//go:build unix && !darwin && !freebsd

package isolation

import (
	"io/fs"
	"syscall"
)

func snapshotStat(info fs.FileInfo) statFingerprint {
	stat := info.Sys().(*syscall.Stat_t)
	return statFingerprint{
		device: uint64(stat.Dev), inode: uint64(stat.Ino), links: uint64(stat.Nlink),
		size: info.Size(), mtime: info.ModTime().UnixNano(),
		ctime: int64(stat.Ctim.Sec)*1e9 + int64(stat.Ctim.Nsec),
	}
}
