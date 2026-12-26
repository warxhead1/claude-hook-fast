package main

// Nothing empties the top of a work disk (~/data2, ~/data3), so whatever a lane leaves
// there stays: 496 entries by December 2026, most of them logs and folders of lanes that
// ended months ago. Both write guards refuse to make a new entry there and name the
// folder that a timer empties. What exists already can be written as before.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const keepAtTop = "KEEP_AT_TOP" // KEEP_AT_TOP=1 in front of the command lets it through

var workDisk = regexp.MustCompile(`^data\d$`)

// strayTop returns the new entry that a write to target would make at the top of a
// work disk, or "".
func strayTop(target string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(home, target)
	if err != nil {
		return ""
	}
	parts := strings.Split(rel, "/")
	if len(parts) < 2 || !workDisk.MatchString(parts[0]) {
		return ""
	}
	disk := filepath.Join(home, parts[0])
	if fi, err := os.Stat(disk); err != nil || !fi.IsDir() {
		return ""
	}
	top := filepath.Join(disk, parts[1])
	if _, err := os.Lstat(top); !os.IsNotExist(err) {
		return ""
	}
	return top
}

// newFolders are the paths that mkdir, git clone and git worktree add would create.
func newFolders(tokens []string, cwd string, vars map[string]*string) (out []string) {
	args := tokens[1:]
	switch filepath.Base(tokens[0]) {
	case "mkdir":
	case "git":
		if _, _, sub, rest := gitParse(tokens); sub != "clone" && (sub != "worktree" || len(rest) == 0 || rest[0] != "add") {
			return nil
		} else {
			args = rest
		}
	default:
		return nil
	}
	for _, a := range args {
		t, ok := expandTok(a, vars)
		if t = expandUser(t); !ok || t == "" || strings.HasPrefix(t, "-") {
			continue
		}
		if !filepath.IsAbs(t) {
			if cwd == "" || filepath.Base(tokens[0]) == "git" { // a branch or an address, as often as a path
				continue
			}
			t = filepath.Join(cwd, t)
		}
		out = append(out, filepath.Clean(t))
	}
	return out
}

func strayMessage(top string) string {
	return fmt.Sprintf("STRAY GUARD: %s would be a new entry at the top of the disk, where nothing ever cleans up.\n"+
		"Throwaway files (logs, clones, renders, trial scripts) go below \"$LANE_SCRATCH\", which a timer empties.\n"+
		"`lane-scratch` prints and makes that folder. What should stay goes one folder up from it.\n"+
		"When it is a lasting place that Eric asked for, put %s=1 in front of the command.\n", top, keepAtTop)
}
