package manager

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func evaluationNativeFileVolume(file *os.File, mountpoint string) (string, error) {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &stat); err != nil {
		return "", err
	}
	mountedOn := unix.ByteSliceToString(stat.Mntonname[:])
	filesystem := unix.ByteSliceToString(stat.Fstypename[:])
	if filepath.Clean(mountedOn) != filepath.Clean(mountpoint) {
		return "", ErrDriver
	}
	return evaluationDigest([]any{stat.Fsid, filesystem, mountedOn}), nil
}
