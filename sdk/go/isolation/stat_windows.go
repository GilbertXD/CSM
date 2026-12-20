package isolation

import (
	"io/fs"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows FileInfo omits the inode and NTFS change time. SameSnapshotFile
// compares identity with os.SameFile. For open files we additionally record
// the change time and link count directly from the pinned handle below.
func snapshotStat(info fs.FileInfo) statFingerprint {
	data := info.Sys().(*syscall.Win32FileAttributeData)
	return statFingerprint{size: info.Size(), mtime: info.ModTime().UnixNano(), ctime: data.CreationTime.Nanoseconds()}
}

func snapshotHandle(file *os.File, info fs.FileInfo) (statFingerprint, error) {
	defer runtime.KeepAlive(file)
	h := windows.Handle(file.Fd())
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &data); err != nil {
		return statFingerprint{}, err
	}
	// FILE_BASIC_INFO, including the trailing alignment padding on x64/arm64.
	var basic struct {
		CreationTime, LastAccessTime, LastWriteTime, ChangeTime int64
		Attributes, Padding                                     uint32
	}
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return statFingerprint{}, err
	}
	return statFingerprint{
		device: uint64(data.VolumeSerialNumber),
		inode:  uint64(data.FileIndexHigh)<<32 | uint64(data.FileIndexLow),
		links:  uint64(data.NumberOfLinks),
		size:   info.Size(), mtime: info.ModTime().UnixNano(), ctime: basic.ChangeTime,
	}, nil
}
