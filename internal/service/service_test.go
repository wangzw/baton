package service

import (
	"slices"
	"testing"
)

func TestTheCommandIsReadBack(t *testing.T) {
	want := []string{"/opt/a b/baton", "daemon", "--home", `/x/"q" \ $1 $$ %n %% & <y> 'z' ü`, "--interval", "30m0s"}
	d := Definition{Command: want, Environment: []string{`HTTPS_PROXY=http://u:"p@x`}, Errors: "/x/errors"}
	if got, err := plistCommand(plist(d)); err != nil || !slices.Equal(got, want) {
		t.Errorf("launchd: %q, %v", got, err)
	}
	if got := systemdCommand(systemdUnit(d)); !slices.Equal(got, want) {
		t.Errorf("systemd: %q", got)
	}
}
