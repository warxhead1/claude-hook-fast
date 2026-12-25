package project

import (
	"os"
	"path/filepath"
	"testing"
)

// makeFakeProjects builds a tempdir mirroring the operator layout:
//
//	<root>/hearth-loom/main/.git/
//	<root>/hearth-loom/wt/.gitkeep   (wt subdir, no .git marker here)
//	<root>/hearth-loom/wt/loom-x/.git/
//	<root>/tengine/.git/             (direct checkout, no worktree level)
//	<root>/orphan/no-git/            (no .git marker anywhere on the path)
func makeFakeProjects(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	must := func(p string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
	mustGit := func(dir string) {
		must(filepath.Join(dir, ".git"))
		if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustGit(filepath.Join(root, "hearth-loom", "main"))
	mustGit(filepath.Join(root, "hearth-loom", "wt", "loom-x"))
	mustGit(filepath.Join(root, "tengine"))
	must(filepath.Join(root, "orphan", "no-git"))
	return root
}

func TestResolve_WorktreeLayout(t *testing.T) {
	root := makeFakeProjects(t)
	t.Setenv("HEARTH_HOOK_PROJECTS_ROOT", root)

	can, wt := Resolve(filepath.Join(root, "hearth-loom", "main"))
	if can != "hearth-loom" || wt != "main" {
		t.Errorf("got (%q, %q), want (hearth-loom, main)", can, wt)
	}

	// cwd deeper than worktree root → resolve to worktree root.
	deep := filepath.Join(root, "hearth-loom", "main", "internal", "hooks")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	can, wt = Resolve(deep)
	if can != "hearth-loom" || wt != "main" {
		t.Errorf("deep: got (%q, %q), want (hearth-loom, main)", can, wt)
	}
}

func TestResolve_DirectCheckout(t *testing.T) {
	root := makeFakeProjects(t)
	t.Setenv("HEARTH_HOOK_PROJECTS_ROOT", root)

	can, wt := Resolve(filepath.Join(root, "tengine"))
	if can != "tengine" || wt != "" {
		t.Errorf("got (%q, %q), want (tengine, \"\")", can, wt)
	}
}

func TestResolve_OutsideConvention(t *testing.T) {
	root := makeFakeProjects(t)
	t.Setenv("HEARTH_HOOK_PROJECTS_ROOT", root)

	// Path with no .git ancestor but UNDER the projects root: we treat
	// the first two path segments as (project, worktree) by convention
	// even when no .git exists yet (operator may have just `mkdir`d
	// the worktree dir prior to clone). This mirrors what
	// MatchesProjectName in internal/executor allows.
	can, wt := Resolve(filepath.Join(root, "orphan", "no-git"))
	if can != "orphan" || wt != "no-git" {
		t.Errorf("got (%q, %q), want (orphan, no-git)", can, wt)
	}

	// Path entirely outside the projects root → basename of cwd,
	// no worktree.
	other := t.TempDir()
	can, wt = Resolve(other)
	if wt != "" {
		t.Errorf("got worktree=%q, want empty for non-convention path", wt)
	}
	if can != filepath.Base(other) {
		t.Errorf("got canonical=%q, want basename %q", can, filepath.Base(other))
	}
}

// A sandbox can leave an empty .git directory in a shared folder. It must not
// become the project of every path below it.
func TestResolve_EmptyGitDirIsNotARepo(t *testing.T) {
	top := t.TempDir()
	leaf := filepath.Join(top, "a", "leaf")
	for _, d := range []string{filepath.Join(top, ".git"), leaf} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if HasRepo(top) {
		t.Error("HasRepo accepted an empty .git directory")
	}
	if can, wt := Resolve(leaf); can != "leaf" || wt != "" {
		t.Errorf("got (%q, %q), want (leaf, \"\")", can, wt)
	}
	if err := os.WriteFile(filepath.Join(leaf, ".git"), []byte("gitdir: /x/.git/worktrees/leaf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !HasRepo(leaf) {
		t.Error("HasRepo rejected a worktree's .git file")
	}
}

func TestResolve_Empty(t *testing.T) {
	if can, wt := Resolve(""); can != "unknown" || wt != "" {
		t.Errorf("got (%q, %q)", can, wt)
	}
}

// TestResolve_BareWorktreesLayout pins the bare-repo worktree layout used
// by Claude Code agents: <project>/.bare/.claude/worktrees/<agent>.
// These are created when Claude Code creates worktrees from a bare clone
// and are currently resolving to worktree=".bare" instead of the agent ID.
// Repro: 6 Agent-tool subagents running with
// cwd=/home/eric/projects/hearth-loom/.bare/.claude/worktrees/agent-<X>
// but emitting worktree=".bare".
func TestResolve_BareWorktreesLayout(t *testing.T) {
	root := makeFakeProjects(t)
	t.Setenv("HEARTH_HOOK_PROJECTS_ROOT", root)

	// Build the bare-worktree layout under hearth-loom.
	agentDir := filepath.Join(root, "hearth-loom", ".bare", ".claude", "worktrees", "agent-aa9752676264a68dd")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	can, wt := Resolve(agentDir)
	if can != "hearth-loom" || wt != "agent-aa9752676264a68dd" {
		t.Errorf("got (%q, %q), want (hearth-loom, agent-aa9752676264a68dd)", can, wt)
	}

	// Verify Display renders correctly — not [.bare], not [.bare] with
	// the bare segment visible.
	display := Display(can, wt)
	if display != "hearth-loom [agent-aa9752676264a68dd]" {
		t.Errorf("Display = %q, want %q", display, "hearth-loom [agent-aa9752676264a68dd]")
	}

	// Nested deeper inside the worktree → worktree string keeps the
	// agent leaf plus the sub-path.
	deep := filepath.Join(agentDir, "internal", "hooks")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	can, wt = Resolve(deep)
	if can != "hearth-loom" || wt != filepath.Join("agent-aa9752676264a68dd", "internal", "hooks") {
		t.Errorf("deep: got (%q, %q), want (hearth-loom, agent-aa9752676264a68dd/internal/hooks)", can, wt)
	}
}

// TestResolve_ClaudeWorktreesLayout pins the canonical
// <project>/.claude/worktrees/<agent> pattern: cwd is 4-deep but the
// resolver must still return (project, agent) instead of (project, ".claude").
// Repro: live agent.activity emission from nervous-bus showing
// worktree=".claude" before this fix.
func TestResolve_ClaudeWorktreesLayout(t *testing.T) {
	root := makeFakeProjects(t)
	t.Setenv("HEARTH_HOOK_PROJECTS_ROOT", root)

	// Build the canonical Claude worktree layout under nervous-bus.
	agentDir := filepath.Join(root, "nervous-bus", ".claude", "worktrees", "agent-a69bbd428f3a2275a")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	can, wt := Resolve(agentDir)
	if can != "nervous-bus" || wt != "agent-a69bbd428f3a2275a" {
		t.Errorf("got (%q, %q), want (nervous-bus, agent-a69bbd428f3a2275a)", can, wt)
	}

	// Nested deeper inside the worktree → worktree string keeps the
	// agent leaf plus the sub-path so subscribers can still distinguish.
	deep := filepath.Join(agentDir, "deep", "nested")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	can, wt = Resolve(deep)
	if can != "nervous-bus" || wt != filepath.Join("agent-a69bbd428f3a2275a", "deep", "nested") {
		t.Errorf("deep: got (%q, %q), want (nervous-bus, agent-a69bbd428f3a2275a/deep/nested)", can, wt)
	}
}

// TestResolve_PreservesPriorBehaviour pins that adding .claude/worktrees
// detection did not regress the existing direct-checkout, bare-worktree,
// or .git-anchored cases.
func TestResolve_PreservesPriorBehaviour(t *testing.T) {
	root := makeFakeProjects(t)
	t.Setenv("HEARTH_HOOK_PROJECTS_ROOT", root)

	cases := []struct {
		cwd, wantCan, wantWT string
	}{
		// hearth-loom bare-worktree layout still resolves to wt name
		{filepath.Join(root, "hearth-loom", "main"), "hearth-loom", "main"},
		// tengine direct-checkout still has empty worktree
		{filepath.Join(root, "tengine"), "tengine", ""},
	}
	for _, c := range cases {
		can, wt := Resolve(c.cwd)
		if can != c.wantCan || wt != c.wantWT {
			t.Errorf("Resolve(%q) = (%q, %q), want (%q, %q)", c.cwd, can, wt, c.wantCan, c.wantWT)
		}
	}
}

// TestResolve_Data2WorktreesLayout pins the 2026-08-24+ convention:
// /home/eric/data2/worktrees/<project>/<name>, where <name> may be an
// agent-<hex> dispatch id OR a human-chosen lane name (board-tab,
// lifecycle-emission, notify-routing are real examples). Both must
// resolve identically — the signal is the LAYOUT, never an "agent-"
// prefix.
func TestResolve_Data2WorktreesLayout(t *testing.T) {
	data2Root := t.TempDir()
	t.Setenv("HEARTH_HOOK_DATA2_WORKTREES_ROOT", data2Root)
	// Legacy projects root must be irrelevant here — point it somewhere
	// that shares nothing with data2Root to prove no cross-talk.
	t.Setenv("HEARTH_HOOK_PROJECTS_ROOT", makeFakeProjects(t))

	cases := []struct {
		name    string
		cwd     string
		wantCan string
		wantWT  string
	}{
		{
			name:    "agent-named lane",
			cwd:     filepath.Join(data2Root, "tengine", "agent-a65396b02f1705f90"),
			wantCan: "tengine",
			wantWT:  "agent-a65396b02f1705f90",
		},
		{
			name:    "human-named lane",
			cwd:     filepath.Join(data2Root, "hearth", "board-tab"),
			wantCan: "hearth",
			wantWT:  "board-tab",
		},
		{
			name:    "human-named lane, another example",
			cwd:     filepath.Join(data2Root, "nervous-bus", "lifecycle-emission"),
			wantCan: "nervous-bus",
			wantWT:  "lifecycle-emission",
		},
		{
			name:    "nested deeper inside the lane",
			cwd:     filepath.Join(data2Root, "hearth", "notify-routing", "internal", "hooks"),
			wantCan: "hearth",
			wantWT:  filepath.Join("notify-routing", "internal", "hooks"),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			can, wt := Resolve(c.cwd)
			if can != c.wantCan || wt != c.wantWT {
				t.Errorf("Resolve(%q) = (%q, %q), want (%q, %q)", c.cwd, can, wt, c.wantCan, c.wantWT)
			}
			can2, wt2, ok := IsData2Worktree(c.cwd)
			if !ok || can2 != c.wantCan || wt2 != c.wantWT {
				t.Errorf("IsData2Worktree(%q) = (%q, %q, %v), want (%q, %q, true)", c.cwd, can2, wt2, ok, c.wantCan, c.wantWT)
			}
		})
	}
}

// TestIsData2Worktree_NonMatches pins the cases that must NOT be
// classified as data2 worktrees: a plain project checkout under the
// legacy root, and a path outside both roots entirely. A false positive
// here would misclassify a real interactive session as a dispatched
// agent and suppress its legitimate notifications.
func TestIsData2Worktree_NonMatches(t *testing.T) {
	data2Root := t.TempDir()
	t.Setenv("HEARTH_HOOK_DATA2_WORKTREES_ROOT", data2Root)

	cases := []struct {
		name string
		cwd  string
	}{
		{"legacy project checkout", "/home/eric/projects/tengine"},
		{"legacy nested worktree", "/home/eric/projects/tengine/.claude/worktrees/agent-x"},
		{"unrelated home path", "/home/eric/Documents/notes"},
		{"data2 root itself, no project/name segments", data2Root},
		{"data2 root plus single segment only", filepath.Join(data2Root, "tengine")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, _, ok := IsData2Worktree(c.cwd); ok {
				t.Errorf("IsData2Worktree(%q) = true, want false", c.cwd)
			}
		})
	}
}

func TestDisplay(t *testing.T) {
	cases := []struct {
		canonical, worktree, want string
	}{
		{"hearth-loom", "main", "hearth-loom [main]"},
		{"hearth-loom", "wt-foo", "hearth-loom [wt-foo]"},
		{"tengine", "", "tengine"},
		{"hearth-loom", "hearth-loom", "hearth-loom"}, // same name → no brackets
	}
	for _, c := range cases {
		if got := Display(c.canonical, c.worktree); got != c.want {
			t.Errorf("Display(%q, %q) = %q, want %q", c.canonical, c.worktree, got, c.want)
		}
	}
}
