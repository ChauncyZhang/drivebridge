package manager

import (
	"os"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

func evaluationNativeFileVolume(file *os.File, _ string) (string, error) {
	var path [32768]uint16
	// WinFsp's volume may have no Mount Manager DOS/GUID alias.
	const volumeNameNT, fileNameOpened = 0x2, 0x8
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &path[0], uint32(len(path)), volumeNameNT|fileNameOpened)
	if err != nil || n == 0 || n >= uint32(len(path)) {
		return "", ErrDriver
	}
	resolved := strings.ToLower(windows.UTF16ToString(path[:n]))
	const prefix = `\device\volume{`
	device, ok := strings.CutPrefix(resolved, prefix)
	if !ok {
		return "", ErrDriver
	}
	id, suffix, ok := strings.Cut(device, "}")
	if !ok || (suffix != "" && !strings.HasPrefix(suffix, `\`)) {
		return "", ErrDriver
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed == uuid.Nil || parsed.String() != id {
		return "", ErrDriver
	}
	return evaluationDigest(prefix + id + "}"), nil
}
