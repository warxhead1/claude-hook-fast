package buildtrace

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// GitID is where a run happened: the checkout, its branch and commit, and for a
// worktree the canonical repo it belongs to. Read from .git files, never by
// running git.
type GitID struct {
	Toplevel  string `json:"toplevel"`
	Repo      string `json:"repo"`
	Branch    string `json:"branch,omitempty"`
	Head      string `json:"head,omitempty"`
	Tree      string `json:"tree,omitempty"` // filled by the publisher
	Worktree  bool   `json:"worktree"`
	Name      string `json:"worktree_name,omitempty"`
	CommonDir string `json:"common_dir"`
	Canonical string `json:"canonical"`
	Bare      bool   `json:"bare"`
}

// Who ran it: agent session ids from the environment, the systemd unit from the
// cgroup, CI runner facts, and the parent process chain.
type Who struct {
	Label         string      `json:"label"`
	ClaudeSession string      `json:"claude_session,omitempty"`
	CodexSession  string      `json:"codex_session,omitempty"`
	Lane          string      `json:"lane,omitempty"`
	OrcaWorktree  string      `json:"orca_worktree,omitempty"`
	Unit          string      `json:"unit,omitempty"`
	CI            *CIInfo     `json:"ci,omitempty"`
	Agent         string      `json:"agent,omitempty"`
	Chain         []ChainLink `json:"chain,omitempty"`
}

type CIInfo struct {
	Runner   string `json:"runner,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Workflow string `json:"workflow,omitempty"`
	Job      string `json:"job,omitempty"`
	RunID    string `json:"run_id,omitempty"`
}

type ChainLink struct {
	Pid  int    `json:"pid"`
	Comm string `json:"comm"`
}

type identity struct {
	Cwd     string
	Git     *GitID
	Who     Who
	sccache *sccacheStats
	tool    string
	Partial bool
}

// gatherIdentity runs while the tool runs, so its cost stays off the wall clock.
func gatherIdentity(dir, tool, verb string) identity {
	id := identity{tool: tool}
	cwd, _ := syscall.Getwd()
	id.Cwd = cwd
	if dir == "" {
		dir = cwd
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	id.Git = gitIdentity(dir)
	id.Who = whoRan()
	if tool == "cargo" && cargoCompiles(verb) && usesSccache() {
		id.sccache = readSccache()
	}
	return id
}

// cargoCompiles reports the cargo verbs that can run rustc. The sccache counters
// are two subprocess calls, so a quick `cargo metadata` or `--version` skips
// them: it cannot reach the 2 s a cache delta needs.
func cargoCompiles(verb string) bool {
	switch verb {
	case "build", "b", "check", "c", "test", "t", "clippy", "bench", "doc", "d", "rustc", "run", "r",
		"install", "nextest", "llvm-cov", "tarpaulin", "xtask", "miri", "fix", "rustdoc":
		return true
	}
	return false
}

func (id identity) apply(rec *Record, end time.Time) {
	rec.Cwd, rec.Git, rec.Who, rec.Partial = id.Cwd, id.Git, id.Who, id.Partial
	if rec.Cwd == "" {
		rec.Cwd, _ = os.Getwd()
	}
	if id.sccache != nil && rec.WallS >= 2 {
		if after := readSccache(); after != nil {
			rec.Cache = &Cache{Sccache: after.delta(id.sccache)}
		}
	}
}

// gitIdentity walks up from dir to the first .git and reads the checkout's
// identity from files. nil outside a repo.
func gitIdentity(dir string) *GitID {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		dotgit := filepath.Join(d, ".git")
		st, err := os.Lstat(dotgit)
		if err == nil && st.IsDir() {
			_, err = os.Lstat(filepath.Join(dotgit, "HEAD")) // an empty .git folder is no repo to git either
		}
		if err == nil {
			return gitFrom(d, dotgit, st.IsDir())
		}
		if d == "/" || d == "." {
			return nil
		}
	}
}

func gitFrom(top, dotgit string, isDir bool) *GitID {
	g := &GitID{Toplevel: top}
	gitdir := dotgit
	if !isDir {
		b, err := readSmall(dotgit)
		if err != nil {
			return nil
		}
		p, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
		if !ok {
			return nil
		}
		gitdir = absFrom(top, strings.TrimSpace(p))
	}
	common := gitdir
	if b, err := readSmall(filepath.Join(gitdir, "commondir")); err == nil {
		common = absFrom(gitdir, strings.TrimSpace(string(b)))
		g.Worktree = true
		g.Name = filepath.Base(gitdir)
	}
	g.CommonDir = common
	cfg, _ := readSmall(filepath.Join(common, "config"))
	g.Bare = configBool(cfg, "core", "bare")
	if strings.HasSuffix(common, "/.git") && !g.Bare {
		g.Canonical = filepath.Dir(common)
	} else {
		g.Canonical = common
	}
	g.Repo = repoName(configValue(cfg, `remote "origin"`, "url"), g.Canonical)
	head, _ := readSmall(filepath.Join(gitdir, "HEAD"))
	h := strings.TrimSpace(string(head))
	if ref, ok := strings.CutPrefix(h, "ref: "); ok {
		g.Branch = strings.TrimPrefix(ref, "refs/heads/")
		g.Head = readRef(common, ref)
	} else {
		g.Head = h
	}
	return g
}

func absFrom(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(base, p))
}

// repoName prefers the origin url's last element, so every worktree and clone
// of one repo groups together; else the canonical directory's name.
func repoName(url, canonical string) string {
	name := ""
	if url != "" {
		url = strings.TrimRight(url, "/")
		if i := strings.LastIndexAny(url, "/:"); i >= 0 {
			name = url[i+1:]
		} else {
			name = url
		}
	}
	if name == "" {
		name = filepath.Base(canonical)
	}
	return strings.TrimSuffix(name, ".git")
}

func readRef(common, ref string) string {
	if b, err := readSmall(filepath.Join(common, ref)); err == nil {
		return strings.TrimSpace(string(b))
	}
	f, err := os.Open(filepath.Join(common, "packed-refs"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	suffix := " " + ref
	for sc.Scan() {
		line := sc.Text()
		if strings.HasSuffix(line, suffix) {
			return strings.TrimSuffix(line, suffix)
		}
	}
	return ""
}

// configValue reads key from [section] of a git config file; enough for
// remote.origin.url and core.bare.
func configValue(cfg []byte, section, key string) string {
	in := false
	for _, raw := range bytes.Split(cfg, []byte("\n")) {
		line := strings.TrimSpace(string(raw))
		if strings.HasPrefix(line, "[") {
			in = strings.EqualFold(strings.Trim(line, "[]"), section)
			continue
		}
		if !in {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func configBool(cfg []byte, section, key string) bool {
	v, _ := strconv.ParseBool(configValue(cfg, section, key))
	return v
}

// agentComms end the parent chain walk: the first one found names the agent.
var agentComms = map[string]bool{
	"claude": true, "codex": true, "agy": true, "gemini": true, "opencode": true, "cursor-agent": true,
	"Runner.Worker": true, "Runner.Listener": true, "orca-ide": true, "sshd": true,
}

func whoRan() Who {
	w := Who{
		ClaudeSession: os.Getenv("CLAUDE_CODE_SESSION_ID"),
		CodexSession:  os.Getenv("CODEX_THREAD_ID"),
		Lane:          os.Getenv("BUILDTRACE_LANE"),
	}
	if o := os.Getenv("ORCA_WORKTREE_ID"); o != "" {
		if _, path, ok := strings.Cut(o, "::"); ok {
			o = path
		}
		w.OrcaWorktree = o
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		w.CI = &CIInfo{Runner: os.Getenv("RUNNER_NAME"), Repo: os.Getenv("GITHUB_REPOSITORY"),
			Workflow: os.Getenv("GITHUB_WORKFLOW"), Job: os.Getenv("GITHUB_JOB"), RunID: os.Getenv("GITHUB_RUN_ID")}
	}
	w.Unit = cgroupUnit()
	w.Chain, w.Agent = parentChain(os.Getppid())
	w.Label = label(w)
	return w
}

func label(w Who) string {
	switch {
	case w.Lane != "":
		return "lane:" + w.Lane
	case w.CI != nil:
		return "ci:" + w.CI.Runner
	case w.ClaudeSession != "":
		return "claude:" + short(w.ClaudeSession)
	case w.CodexSession != "":
		return "codex:" + short(w.CodexSession)
	case w.Agent != "":
		return "agent:" + w.Agent
	case w.Unit != "" && !strings.HasPrefix(w.Unit, "app-") && !strings.HasSuffix(w.Unit, ".scope"):
		return "unit:" + w.Unit
	case len(w.Chain) > 0:
		return "proc:" + w.Chain[len(w.Chain)-1].Comm
	}
	return "unknown"
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// cgroupUnit is the innermost systemd unit in this process's cgroup path.
func cgroupUnit() string {
	b, err := readSmall("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(b))
	if i := strings.LastIndex(line, "::"); i >= 0 {
		line = line[i+2:]
	}
	parts := strings.Split(line, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		p := parts[i]
		if strings.HasSuffix(p, ".service") || strings.HasSuffix(p, ".scope") {
			return p
		}
	}
	return ""
}

// parentChain walks up from pid until init or an agent process, at most 12 steps.
func parentChain(pid int) ([]ChainLink, string) {
	var chain []ChainLink
	for i := 0; i < 12 && pid > 1; i++ {
		comm, ppid := procStat(pid)
		if comm == "" {
			break
		}
		chain = append(chain, ChainLink{Pid: pid, Comm: comm})
		if agentComms[comm] {
			return chain, comm
		}
		pid = ppid
	}
	return chain, ""
}

// procStat reads comm and ppid from /proc/<pid>/stat (comm may hold spaces and parens).
func procStat(pid int) (string, int) {
	b, err := readSmall("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", 0
	}
	s := string(b)
	l, r := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if l < 0 || r < l {
		return "", 0
	}
	f := strings.Fields(s[r+1:])
	if len(f) < 2 {
		return "", 0
	}
	ppid, _ := strconv.Atoi(f[1])
	return s[l+1 : r], ppid
}
