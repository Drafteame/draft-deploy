package commands

import (
	"runtime/debug"
	"testing"
)

func TestToolVersion(t *testing.T) {
	none := func() (*debug.BuildInfo, bool) { return nil, false }
	vcs := func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "89bc89e0b3abd3ab8390f1a0976b44c0ef7f7a63"}}}, true
	}
	for name, c := range map[string]struct {
		version, commit string
		info            func() (*debug.BuildInfo, bool)
		want            string
	}{
		"flags":      {"v0.12.0", "89bc89e", none, "v0.12.0+89bc89e"},
		"build info": {"v0.12.0", "", vcs, "v0.12.0+89bc89e"},
		"neither":    {"development", "", none, "development"},
	} {
		if got := toolVersion(c.version, c.commit, c.info); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
