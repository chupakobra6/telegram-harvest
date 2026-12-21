package main

import (
	"strings"
	"testing"
)

func TestArinaPictureCLI(t *testing.T) {
	for _, tc := range []struct {
		profile, want string
		args          []string
	}{
		{"study", "only for profile main", nil},
		{"main", "usage:", []string{"--png", "file", "--apply", "true"}},
		{"main", "usage:", []string{"--png", "file", "--bot", "other"}},
		{"main", "cannot open PNG", []string{"--png", "/not/a/cover.png"}},
	} {
		code, out, err := runCommand(t, append([]string{"--profile", tc.profile, "arina-description-picture"}, tc.args...), map[string]string{"HOME": t.TempDir(), "TG_HARVEST_DAILY_APP_ID": "", "TG_HARVEST_DAILY_APP_HASH": ""})
		if code != 1 || out != "" || !strings.Contains(err, tc.want) {
			t.Fatalf("unexpected result: %d %s %s", code, out, err)
		}
	}
}
