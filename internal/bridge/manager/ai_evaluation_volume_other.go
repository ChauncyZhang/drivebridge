//go:build !darwin && !windows

package manager

import "os"

func evaluationNativeFileVolume(*os.File, string) (string, error) { return "", ErrDriver }
