// Package project resolves a working directory to a canonical
// (project, worktree) pair so host hooks emit consistent identity
// across direct checkouts and worktree-style layouts.
//
// The operator's worktree convention is documented in CLAUDE.md
// ("Worktree discipline"):
//
//	Direct checkout:  /home/eric/projects/<project>
//	Bare-repo wt:     /home/eric/projects/<project>/<worktree>
//	                  e.g. /home/eric/projects/hearth-loom/main
//	                       /home/eric/projects/hearth-loom/wt/<branch>
//
// Since the 2026-08-24 ruling, ALL agent/isolation worktrees (dispatched
// Task-tool agents AND human-opened isolated lanes) live under a
// dedicated root instead of nested under a project checkout:
//
//	Data2 worktree:   /home/eric/data2/worktrees/<project>/<name>
//	                  e.g. /home/eric/data2/worktrees/tengine/agent-a65396b0
//	                       /home/eric/data2/worktrees/hearth/board-tab
//
// <name> may be a dispatch id (agent-<hex>) OR a human-chosen lane name
// (board-tab, lifecycle-emission, notify-routing are real examples) — the
// signal is the LAYOUT (path prefix + exactly two segments), never an
// "agent-" prefix. See IsData2Worktree.
//
// Before this helper, hooks emitted `project: basename(cwd)`, which
// surfaces "main" for everyone using the standard worktree layout —
// uninformative and indistinguishable from genuinely-named directories
// across projects. This helper returns:
//
//	canonical: "hearth-loom"  (the repo / brand identity)
//	worktree:  "main"         (which checkout inside the repo)
//
// For direct checkouts where the cwd basename IS the project, worktree
// is "" — callers render it as just `<canonical>`.
//
// Composite display: `Display(canonical, worktree)` → "hearth-loom [main]"
// for the worktree case, "tengine" for the direct-checkout case.
//
// Mirrors internal/executor/project_path.go::MatchesProjectName so the
// validator and the hook agree on what "project" means.
package project

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// knownProjectsRoot is the prefix beneath which every <project> /
// <project>/<wt> layout lives. Operator convention. Override with
// $HEARTH_HOOK_PROJECTS_ROOT for tests or non-default layouts.
const knownProjectsRoot = "/home/eric/projects"

// knownData2OrcaRoot holds Orca workspaces, <root>/<project>/<workspace>.
// Override with $HEARTH_HOOK_DATA2_ORCA_ROOT.
const knownData2OrcaRoot = "/home/eric/data2/orca"

// knownData2WorktreesRoot is the prefix beneath which every dispatched-
// agent / isolated-lane worktree lives per the 2026-08-24 relocation
// ruling (nervous-bus worktrees.md). Override with
// $HEARTH_HOOK_DATA2_WORKTREES_ROOT for tests or non-default layouts.
const knownData2WorktreesRoot = "/home/eric/data2/worktrees"

// Resolve returns the canonical project name and worktree (when one
// applies) for cwd. The lookup walks ancestors until it finds a .git
// marker; the project name is then derived from the layout:
//
//	.../projects/<project>                          → canonical=<project>, worktree=""
//	.../projects/<project>/<wt>                     → canonical=<project>, worktree=<wt>
//	.../projects/<project>/<wt>/sub                 → canonical=<project>, worktree=<wt>
//	.../projects/<project>/.claude/worktrees/<x>    → canonical=<project>, worktree=<x>
//	.../projects/<project>/.claude/worktrees/<x>/y  → canonical=<project>, worktree=<x>/y
//
// When cwd isn't under the conventional projects root, we fall back to
// the .git ancestor's basename for canonical and leave worktree empty
// (the most we can know without operator convention).
//
// Empty inputs return ("unknown", "").
func Resolve(cwd string) (canonical, worktree string) {
	if cwd == "" {
		return "unknown", ""
	}

	// Cron lanes (auto-<family>-run-<N>-<ts>) are labelled by family, wherever
	// they sit: the per-run directory and its container are never the project.
	if fam, seg, ok := cronFamily(cwd); ok {
		return fam, seg
	}

	// Orca workspaces: <data2 orca root>/<project>/<workspace>[/...].
	if can, wt, ok := fromPrefixLayout(cwd, data2OrcaRoot()); ok {
		return can, wt
	}

	// Dispatched-agent / isolated-lane worktrees live under a wholly
	// separate root (data2), unrelated to knownProjectsRoot — check this
	// first since it never overlaps with the legacy layouts below.
	if can, wt, ok := IsData2Worktree(cwd); ok {
		return can, wt
	}

	root := projectsRoot()

	// Check for the bare-worktree layout first (more specific path).
	if can, wt, ok := fromBareWorktreesLayout(cwd, root); ok {
		return can, wt
	}

	// Then check for the .claude/worktrees/<agent> pattern directly on cwd,
	// because the .git ancestor for those worktrees lives elsewhere (Claude
	// manages the worktree under <project>/.claude/worktrees/), so the
	// generic git-ancestor walk maps them to <project>/.claude instead of
	// the agent leaf. Operator convention is to surface the agent name.
	if can, wt, ok := fromClaudeWorktreesLayout(cwd, root); ok {
		return can, wt
	}

	// First find the nearest .git ancestor — that anchors the worktree.
	wtRoot := findGitAncestor(cwd)
	if wtRoot == "" {
		// No git ancestor reachable; fall back to convention parsing.
		return fromLayout(cwd, root)
	}

	// Map the worktree root to the convention.
	can, wt := fromLayout(wtRoot, root)
	return can, wt
}

// fromClaudeWorktreesLayout detects the canonical Claude-managed
// worktree layout: <root>/<project>/.claude/worktrees/<agent>[/...].
// When matched, worktree = <agent> (or <agent>/<sub>/... if the cwd is
// nested deeper inside the worktree).
//
// Returns (canonical, worktree, true) on a match. Returns ok=false when
// the cwd doesn't contain the `.claude/worktrees/` segment under the
// projects root.
// fromBareWorktreesLayout detects the bare-repo worktree layout used by
// Claude Code agents: <root>/<project>/.bare/.claude/worktrees/<agent>[/...].
// When matched, worktree = <agent> (or <agent>/<sub>/... if nested deeper).
//
// Returns (canonical, worktree, true) on a match. Returns ok=false when
// the cwd doesn't contain the `.bare/.claude/worktrees/` segment under the
// projects root.
func fromBareWorktreesLayout(cwd, root string) (canonical, worktree string, ok bool) {
	clean := filepath.Clean(cwd)
	rootClean := filepath.Clean(root)

	rel, err := filepath.Rel(rootClean, clean)
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	// Need at least <project>/.bare/.claude/worktrees/<agent>
	if len(parts) < 5 {
		return "", "", false
	}
	if parts[1] != ".bare" || parts[2] != ".claude" || parts[3] != "worktrees" {
		return "", "", false
	}
	can := parts[0]
	wt := strings.Join(parts[4:], string(filepath.Separator))
	return can, wt, true
}

// IsData2Worktree reports whether cwd falls under the data2 worktree
// convention, <data2 root>/<project>/<name>[/...], and if so returns the
// (canonical, worktree) split. Per the 2026-08-24 relocation ruling this
// layout is used for EVERY dispatched-agent or isolation worktree — the
// <name> segment may be a dispatch id (agent-<hex>) or a human-chosen
// lane name, so this matches on layout (root prefix + at least two path
// segments), never an "agent-" substring. A match here means cwd is
// unambiguously an agent/isolation worktree, never a direct checkout —
// direct checkouts live under the unrelated knownProjectsRoot tree.
func IsData2Worktree(cwd string) (canonical, worktree string, ok bool) {
	return fromData2WorktreesLayout(cwd, data2WorktreesRoot())
}

// fromData2WorktreesLayout matches <root>/<project>/<name>[/...] and
// returns worktree = <name> (or <name>/<sub>/... when cwd is nested
// deeper inside the worktree, mirroring fromClaudeWorktreesLayout).
func fromData2WorktreesLayout(cwd, root string) (canonical, worktree string, ok bool) {
	clean := filepath.Clean(cwd)
	rootClean := filepath.Clean(root)

	rel, err := filepath.Rel(rootClean, clean)
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	// Need at least <project>/<name>.
	if len(parts) < 2 {
		return "", "", false
	}
	can := parts[0]
	// <can> may be a lane container (edge-and-analysis, uipolish), not the repo.
	// The worktree's own .git file names the repo; for a deleted worktree the
	// surviving siblings vote and must agree.
	if repo := repoOfWorktree(filepath.Join(rootClean, parts[0], parts[1])); repo != "" {
		can = repo
	} else if repo := containerVote(filepath.Join(rootClean, parts[0])); repo != "" {
		can = repo
	}
	wt := strings.Join(parts[1:], string(filepath.Separator))
	return can, wt, true
}

// fromPrefixLayout matches <root>/<project>/<name>[/...] with no repo lookup.
func fromPrefixLayout(cwd, root string) (canonical, worktree string, ok bool) {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(cwd))
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 2 || strings.HasPrefix(parts[0], "_") || strings.HasPrefix(parts[0], ".") {
		return "", "", false
	}
	return parts[0], strings.Join(parts[1:], string(filepath.Separator)), true
}

var cronRe = regexp.MustCompile(`(?:^|-)(auto-.+?)-run-\d+-\d{8}T\d{4,6}Z?$`)

// cronFamily mirrors nervous-bus adapters/transcripts/project.py _cron_family.
func cronFamily(cwd string) (family, segment string, ok bool) {
	parts := strings.Split(filepath.Clean(cwd), string(filepath.Separator))
	for i := len(parts) - 1; i >= 0; i-- {
		if m := cronRe.FindStringSubmatch(parts[i]); m != nil {
			return m[1], parts[i], true
		}
	}
	return "", "", false
}

// repoOfWorktree reads <dir>/.git. A linked worktree's .git is a file
// "gitdir: <repo>/.git/worktrees/<id>" (or <repo>/.bare/worktrees/<id>, or
// <repo>.git/worktrees/<id>); the repo is the directory that holds it.
// Returns "" for a standalone clone, a missing dir, or any other shape.
func repoOfWorktree(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(b))
	if !strings.HasPrefix(line, "gitdir:") {
		return ""
	}
	gd := filepath.Clean(strings.TrimSpace(strings.TrimPrefix(line, "gitdir:")))
	sep := string(filepath.Separator)
	i := strings.LastIndex(gd, sep+"worktrees"+sep)
	if i < 0 {
		return ""
	}
	common := gd[:i]
	switch filepath.Base(common) {
	case ".git", ".bare":
		common = filepath.Dir(common)
	default:
		common = strings.TrimSuffix(common, ".git")
	}
	name := filepath.Base(common)
	if name == "." || name == sep {
		return ""
	}
	return name
}

const containerVoteKids = 40

// containerVote names the repo of a lane container from the worktrees still in
// it. Every child that is a linked worktree votes; one disagreement means no answer.
func containerVote(container string) string {
	ents, err := os.ReadDir(container)
	if err != nil {
		return ""
	}
	seen := ""
	n := 0
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if n++; n > containerVoteKids {
			break
		}
		repo := repoOfWorktree(filepath.Join(container, e.Name()))
		if repo == "" {
			continue
		}
		if seen != "" && seen != repo {
			return ""
		}
		seen = repo
	}
	return seen
}

func data2OrcaRoot() string {
	if v := os.Getenv("HEARTH_HOOK_DATA2_ORCA_ROOT"); v != "" {
		return filepath.Clean(v)
	}
	return knownData2OrcaRoot
}

// Data2WorktreesRoot is the root every agent and isolated-lane worktree lives
// under (env override honored), for callers outside this package.
func Data2WorktreesRoot() string { return data2WorktreesRoot() }

func data2WorktreesRoot() string {
	if v := os.Getenv("HEARTH_HOOK_DATA2_WORKTREES_ROOT"); v != "" {
		return filepath.Clean(v)
	}
	return knownData2WorktreesRoot
}

func fromClaudeWorktreesLayout(cwd, root string) (canonical, worktree string, ok bool) {
	clean := filepath.Clean(cwd)
	rootClean := filepath.Clean(root)

	rel, err := filepath.Rel(rootClean, clean)
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", "", false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	// Need at least <project>/.claude/worktrees/<agent>
	if len(parts) < 4 {
		return "", "", false
	}
	if parts[1] != ".claude" || parts[2] != "worktrees" {
		return "", "", false
	}
	can := parts[0]
	wt := strings.Join(parts[3:], string(filepath.Separator))
	return can, wt, true
}

// Display renders (canonical, worktree) into the operator-preferred
// "project [worktree]" form. Returns just the canonical name for
// direct checkouts.
func Display(canonical, worktree string) string {
	if worktree == "" || worktree == canonical {
		return canonical
	}
	return canonical + " [" + worktree + "]"
}

func projectsRoot() string {
	if v := os.Getenv("HEARTH_HOOK_PROJECTS_ROOT"); v != "" {
		return filepath.Clean(v)
	}
	return knownProjectsRoot
}

// fromLayout maps a directory (the worktree root, or cwd when no git
// ancestor is found) to (canonical, worktree) using the conventional
// layout under root. Returns ("<basename>", "") for paths outside
// the convention.
func fromLayout(dir, root string) (canonical, worktree string) {
	clean := filepath.Clean(dir)
	rootClean := filepath.Clean(root)

	rel, err := filepath.Rel(rootClean, clean)
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		// Outside the conventional root — use basename only.
		base := filepath.Base(clean)
		if base == "" || base == "/" || base == "." {
			return "unknown", ""
		}
		return base, ""
	}

	parts := strings.Split(rel, string(filepath.Separator))
	switch {
	case len(parts) == 0 || parts[0] == "":
		return "unknown", ""
	case len(parts) == 1:
		// .../projects/<project>  — direct checkout
		return parts[0], ""
	default:
		// .../projects/<project>/<worktree>[/...]
		// Worktree is the immediate child; sub-paths get folded into it
		// only when the operator nested further (rare). Keep just one
		// segment for the worktree to stay readable in displays.
		return parts[0], parts[1]
	}
}

// HasRepo reports whether dir/.git marks a repository: a pointer file, or a
// directory that holds HEAD. Sandboxes leave empty .git directories in shared
// folders, and git does not accept one as a repository either.
func HasRepo(dir string) bool {
	g := filepath.Join(dir, ".git")
	fi, err := os.Stat(g)
	if err == nil && fi.IsDir() {
		_, err = os.Stat(filepath.Join(g, "HEAD"))
	}
	return err == nil
}

// findGitAncestor walks up from start looking for a .git marker (file or
// directory — git worktrees use a regular file pointing at the bare repo).
// Bounded to 12 levels so a pathological cwd never spins forever.
func findGitAncestor(start string) string {
	cur := filepath.Clean(start)
	for i := 0; i < 12; i++ {
		if HasRepo(cur) {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
	return ""
}
