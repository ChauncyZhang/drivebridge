package ai

import (
	"golang.org/x/sys/windows"
	"os"
)

func repositoryFileIdentity(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", ErrEvidenceIntegrity
	}
	var identity windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &identity); err != nil {
		return "", err
	}
	return hashJSON([]any{"original_windows_file_v1", identity.VolumeSerialNumber, identity.FileIndexHigh, identity.FileIndexLow}), nil
}

func openRepositoryReadOnly(path string) (*os.File, error) {
	return os.Open(path)
}
