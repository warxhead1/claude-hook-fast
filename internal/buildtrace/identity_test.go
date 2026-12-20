package buildtrace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestIdentityNormalClone(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	git(t, root, "init", "-q", "-b", "main", src)
	git(t, src, "commit", "-q", "--allow-empty", "-m", "one")
	clone := filepath.Join(root, "my-clone")
	git(t, root, "clone", "-q", "file://"+src+"/", clone)
	sub := filepath.Join(clone, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	g := gitIdentity(sub)
	if g == nil {
		t.Fatal("no identity")
	}
	want := GitID{Toplevel: clone, Repo: "src", Branch: "main", Head: git(t, clone, "rev-parse", "HEAD"),
		CommonDir: filepath.Join(clone, ".git"), Canonical: clone}
	if *g != want {
		t.Fatalf("got %+v\nwant %+v", *g, want)
	}
}

func TestIdentityBareRepoWorktree(t *testing.T) {
	root := t.TempDir()
	bare := filepath.Join(root, "proj.git")
	git(t, root, "init", "-q", "--bare", "-b", "main", bare)
	seed := filepath.Join(root, "seed")
	git(t, root, "clone", "-q", bare, seed)
	git(t, seed, "commit", "-q", "--allow-empty", "-m", "one")
	git(t, seed, "push", "-q", "origin", "main")
	wt := filepath.Join(root, "worktrees", "lane-7")
	git(t, bare, "worktree", "add", "-q", "-b", "lane-7", wt, "main")
	git(t, bare, "pack-refs", "--all") // HEAD's branch now resolves only from packed-refs
	g := gitIdentity(wt)
	if g == nil {
		t.Fatal("no identity")
	}
	want := GitID{Toplevel: wt, Repo: "proj", Branch: "lane-7", Head: git(t, wt, "rev-parse", "HEAD"),
		Worktree: true, Name: "lane-7", CommonDir: bare, Canonical: bare, Bare: true}
	if *g != want {
		t.Fatalf("got %+v\nwant %+v", *g, want)
	}
}

func TestIdentityWorktreeOfNormalCheckoutAndDetachedHead(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "canon")
	git(t, root, "init", "-q", "-b", "main", main)
	git(t, main, "commit", "-q", "--allow-empty", "-m", "one")
	git(t, main, "remote", "add", "origin", "git@github.com:someone/canon-repo.git")
	head := git(t, main, "rev-parse", "HEAD")
	wt := filepath.Join(root, "wt")
	git(t, main, "worktree", "add", "-q", "--detach", wt, head)
	g := gitIdentity(wt)
	want := GitID{Toplevel: wt, Repo: "canon-repo", Head: head, Worktree: true, Name: "wt",
		CommonDir: filepath.Join(main, ".git"), Canonical: main}
	if g == nil || *g != want {
		t.Fatalf("got %+v\nwant %+v", g, want)
	}
	if gitIdentity(t.TempDir()) != nil {
		t.Fatal("a directory outside any repo has no identity")
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		tool   string
		verb   string
		dir    string
		traced bool
	}{
		{"go", []string{"test", "-run", "X", "./..."}, "go", "test", "", true},
		{"go", []string{"-C", "sub", "build", "./cmd/x"}, "go", "build", "sub", true},
		{"go", []string{"env", "GOPATH"}, "go", "env", "", false},
		{"go", []string{"list", "-json"}, "go", "list", "", false},
		{"make", []string{"-j4", "-C", "dir", "gate", "V=1"}, "make", "gate", "dir", true},
		{"make", nil, "make", "(default)", "", true},
		{"make", []string{"-j", "8", "build", "test"}, "make", "build test", "", true},
		{"make", []string{"--version"}, "make", "(default)", "", false},
		{"npm", []string{"run", "build", "--", "--x"}, "npm", "run:build", "", true},
		{"npm", []string{"--version"}, "npm", "", "", false},
		{"npm", []string{"ci"}, "npm", "ci", "", true},
		{"python3", []string{"-m", "pytest", "-q", "tests"}, "pytest", "pytest", "", true},
		{"python3", []string{"-B", "-m", "pytest"}, "pytest", "pytest", "", true},
		{"python3", []string{"-m", "http.server"}, "python3", "", "", false},
		{"python3", []string{"script.py", "-m", "pytest"}, "python3", "", "", false},
		{"python3", []string{"-c", "print(1)"}, "python3", "", "", false},
		{"pytest", []string{"-x"}, "pytest", "pytest", "", true},
		{"blender", []string{"-b", "f.blend", "--python", "/x/bake.py"}, "blender", "python:bake.py", "", true},
		{"blender", []string{"f.blend"}, "blender", "background", "", false},
		{"cargo", []string{"+nightly", "test", "-p", "x"}, "cargo", "test", "", true},
		{"gate.sh", []string{"--fast"}, "gate.sh", "gate", "", true},
	}
	for _, c := range cases {
		tool, verb, dir, traced := classify(c.name, c.args)
		if tool != c.tool || verb != c.verb || dir != c.dir || traced != c.traced {
			t.Errorf("classify(%s %v) = %q %q %q %v, want %q %q %q %v", c.name, c.args,
				tool, verb, dir, traced, c.tool, c.verb, c.dir, c.traced)
		}
	}
}

func TestRedactArgs(t *testing.T) {
	got := redactArgs([]string{"--token", "abc", "--api-key=xyz", "GITHUB_TOKEN=q", "build", strings.Repeat("x", 300)})
	want := []string{"--token", "***", "--api-key=***", "GITHUB_TOKEN=***", "build", strings.Repeat("x", 200) + "..."}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v", got)
	}
	many := make([]string, 40)
	if n := len(redactArgs(many)); n != maxArgs+1 {
		t.Fatalf("argv bounded to %d+1, got %d", maxArgs, n)
	}
}

func TestParentChainStopsAtAgent(t *testing.T) {
	chain, _ := parentChain(os.Getpid())
	if len(chain) == 0 || chain[0].Pid != os.Getpid() {
		t.Fatalf("chain starts at the given pid: %+v", chain)
	}
	if label(Who{Unit: "host-load.service"}) != "unit:host-load.service" {
		t.Fatal("a plain service unit names who ran it")
	}
	if label(Who{ClaudeSession: "5a76caea-3e41", Unit: "app-x.scope"}) != "claude:5a76caea" {
		t.Fatal("a claude session wins over its terminal scope")
	}
	if label(Who{CI: &CIInfo{Runner: "r1"}, ClaudeSession: "x"}) != "ci:r1" {
		t.Fatal("CI wins")
	}
}

func TestCargoCompilesOnlyForVerbsThatRunRustc(t *testing.T) {
	for _, v := range []string{"build", "test", "check", "clippy", "run", "xtask"} {
		if !cargoCompiles(v) {
			t.Errorf("%q compiles", v)
		}
	}
	for _, v := range []string{"", "metadata", "locate-project", "--version", "version", "tree", "fmt"} {
		if cargoCompiles(v) {
			t.Errorf("%q is quick and must skip the sccache read", v)
		}
	}
}
