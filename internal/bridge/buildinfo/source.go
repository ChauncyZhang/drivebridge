package buildinfo

import "runtime/debug"

// CleanSourceRevision identifies an executable built from a clean checkout.
func CleanSourceRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var revision, modified string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value
		}
	}
	if modified != "false" {
		return ""
	}
	return revision
}
