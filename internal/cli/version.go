package cli

import (
	"runtime/debug"
	"strings"
)

// releaseVersion is set by the release build through -ldflags
// (.goreleaser.yaml). It stays empty in every other build.
var releaseVersion string

// Version is this binary's version, without a leading "v": the release's, or
// the one the Go toolchain recorded for `go install` and `go build`, or "dev".
func Version() string {
	info, _ := debug.ReadBuildInfo()
	return resolveVersion(releaseVersion, info)
}

func resolveVersion(release string, info *debug.BuildInfo) string {
	if release != "" {
		return strings.TrimPrefix(release, "v")
	}
	if info == nil || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "dev"
	}
	return strings.TrimPrefix(info.Main.Version, "v")
}
