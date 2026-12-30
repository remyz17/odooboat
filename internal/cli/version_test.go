package cli

import (
	"runtime/debug"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	built := func(version string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: version}}
	}
	for _, tc := range []struct {
		name, release string
		info          *debug.BuildInfo
		want          string
	}{
		{"release build", "0.1.0-alpha.1", built("v0.0.0-20261228180000-8cad17b400a5+dirty"), "0.1.0-alpha.1"},
		{"release build with a v", "v0.1.0", nil, "0.1.0"},
		{"go install", "", built("v0.1.0"), "0.1.0"},
		{"go build of a commit", "", built("v0.0.0-20261228180000-8cad17b400a5+dirty"), "0.0.0-20261228180000-8cad17b400a5+dirty"},
		{"go run", "", built("(devel)"), "dev"},
		{"no version", "", built(""), "dev"},
		{"no build information", "", nil, "dev"},
	} {
		if got := resolveVersion(tc.release, tc.info); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
