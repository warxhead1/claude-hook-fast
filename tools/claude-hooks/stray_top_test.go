package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStrayGuard(t *testing.T) {
	home := t.TempDir()
	home, _ = filepath.EvalSymlinks(home)
	t.Setenv("HOME", home)
	t.Setenv("LANE_SCRATCH", home+"/data2/orca/game/_evidence/2026-12-26/lane/scratch")
	for _, d := range []string{"data2/orca/game", "data2/tmp", "projects/game"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for cmd, stray := range map[string]string{
		"mkdir -p ~/data2/fix70/out && cp a.log ~/data2/fix70/out/": "data2/fix70",
		"mkdir $HOME/data2/fix70":                                   "data2/fix70",
		"D=~/data2/fix70; mkdir -p \"$D/out\"":                      "data2/fix70",
		"cd ~/data2 && mkdir fix70":                                 "data2/fix70",
		"make > ~/data2/gate-1.log 2>&1":                            "data2/gate-1.log",
		"make | tee ~/data2/gate-1.log":                             "data2/gate-1.log",
		"cp a.log ~/data2/gate-1.log":                               "data2/gate-1.log",
		"git clone https://github.com/a/b ~/data2/b":                "data2/b",
		"git -C ~/projects/game worktree add -b x ~/data2/game-x":   "data2/game-x",

		"mkdir -p ~/data2/orca/game/_evidence/2026-12-26/lane":         "",
		"mkdir -p \"$LANE_SCRATCH/out\"":                               "",
		"make > ~/data2/tmp/gate-1.log":                                "",
		"KEEP_AT_TOP=1 mkdir ~/data2/photos":                           "",
		"KEEP_AT_TOP=1; mkdir ~/data2/photos":                          "",
		"ls ~/data2/fix70; cat ~/data2/gate-1.log > /dev/null":         "",
		"mkdir -p ~/data3/x":                                           "", // no such disk
		"mkdir -p ~/projects/new":                                      "",
		"cd ~/projects/game && mkdir data2":                            "",
		"git -C ~/projects/game worktree add ~/data2/orca/game/x main": "",
	} {
		got := ""
		for _, v := range bashGuardViolations(cmd, home+"/projects/game", false) {
			if v.Rule != ruleStray {
				t.Errorf("%s: %+v", cmd, v)
			}
			if got == "" {
				got = strings.TrimPrefix(strings.Fields(v.Why)[2], home+"/")
			}
		}
		if got != stray {
			t.Errorf("%s\n got %q, want %q", cmd, got, stray)
		}
	}
	if strayTop(home+"/data2/notes.md") == "" || strayTop(home+"/data2/tmp/notes.md") != "" || strayTop("/etc/x") != "" {
		t.Error("the Write tool asks strayTop directly")
	}
}
