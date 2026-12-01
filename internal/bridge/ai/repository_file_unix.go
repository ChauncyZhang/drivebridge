//go:build !windows

package ai

import (
	"os"
	"syscall"
)

func repositoryFileIdentity(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return "", ErrEvidenceIntegrity
	}
	return hashJSON([]any{"original_unix_file_v1", uint64(stat.Dev), uint64(stat.Ino)}), nil
}

func openRepositoryReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
