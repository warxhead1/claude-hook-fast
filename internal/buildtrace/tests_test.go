package buildtrace

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestLibtestTimesTakesTheTimesOut(t *testing.T) {
	in := "running 3 tests\ntest a::b ... ok <0.041s>\ntest c - should panic ... ok <0.000s>\ntest d ... FAILED <1.500s>\ntest e ... ignored\nvalue <3 left\ntest result: FAILED.\n"
	want := "running 3 tests\ntest a::b ... ok\ntest c - should panic ... ok\ntest d ... FAILED\ntest e ... ignored\nvalue <3 left\ntest result: FAILED.\n"
	for _, r := range []struct {
		name string
		wrap func(*strings.Reader) (out string, all []TestTime)
	}{
		{"whole", func(s *strings.Reader) (string, []TestTime) {
			var b bytes.Buffer
			a := libtestTimes(s, &b)
			return b.String(), a
		}},
		{"byte by byte", func(s *strings.Reader) (string, []TestTime) {
			var b bytes.Buffer
			a := libtestTimes(iotest.OneByteReader(s), &b)
			return b.String(), a
		}},
	} {
		got, all := r.wrap(strings.NewReader(in))
		if got != want {
			t.Errorf("%s: output\n%q\nwant\n%q", r.name, got, want)
		}
		if len(all) != 4 || all[0] != (TestTime{"a::b", 41, "ok"}) || all[1].Name != "c" || all[2] != (TestTime{"d", 1500, "FAIL"}) || all[3].Status != "ign" {
			t.Errorf("%s: times %v", r.name, all)
		}
	}
}

func TestAHangingTestIsShownBeforeItsResult(t *testing.T) {
	var out bytes.Buffer
	r := iotest.DataErrReader(strings.NewReader("test slow ... "))
	libtestTimes(r, &out)
	if out.String() != "test slow ... " {
		t.Errorf("got %q", out.String())
	}
}

func TestGoWantsTimes(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	for args, want := range map[string]bool{
		"test ./...": true, "test -v -run X ./a": true, "test -count=1 example.com/x/y": true, "-C dir test ./a": true,
		"test": false, "test -run X": false, "test -json ./...": false, "test -bench . ./a": false, "test -c ./a": false,
		"test ./a -args -x": false, "test -exec=w ./a": false,
	} {
		if got := goWantsTimes(strings.Fields(args)); got != want {
			t.Errorf("%s: %v", args, got)
		}
	}
	if got := goJSONArgs(strings.Fields("-C d test -v ./a")); !slices.Equal(got, strings.Fields("-C d test -json -v ./a")) {
		t.Error(got)
	}
}

// The traced output of go test must be the native one, apart from the times and the package order.
func TestGoOutputIsTheNativeOne(t *testing.T) {
	real, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go")
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":           "module m\n\ngo 1.24\n",
		"good/a_test.go":   "package a\nimport (\"testing\";\"fmt\")\nfunc TestA(t *testing.T){ fmt.Println(\"noise\"); t.Log(\"quiet\") }\n",
		"bad/b_test.go":    "package b\nimport (\"testing\";\"fmt\")\nfunc TestOK(t *testing.T){ t.Log(\"quiet\") }\nfunc TestBad(t *testing.T){ fmt.Println(\"said\"); t.Run(\"s\",func(t *testing.T){ t.Error(\"no\"); t.Run(\"deep\",func(t *testing.T){ t.Error(\"deeper\") }) }) }\n",
		"broken/c_test.go": "package c\nimport \"testing\"\nfunc TestX(t *testing.T){ undefined() }\n",
		"panics/d_test.go": "package d\nimport \"testing\"\nfunc TestP(t *testing.T){ panic(\"boom\") }\n",
		"none/n.go":        "package none\n",
	} {
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	noise := regexp.MustCompile(`\d+\.\d+s|\(cached\)|0x[0-9a-f]+\??|\+0x\w+|goroutine \d+|\d+\.\d+ms`)
	run := func(args ...string) string {
		c := exec.Command(real, args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off")
		out, _ := c.Output()
		return string(out)
	}
	for _, args := range [][]string{{"test", "./good"}, {"test", "./bad"}, {"test", "./panics"}, {"test", "./broken"}, {"test", "./none"}, {"test", "-v", "./bad"}, {"test", "-run", "Nope", "./good"}} {
		tap := &goTap{verbose: slices.Contains(args, "-v"), pkgs: map[string]*goPkg{}}
		var out, errs bytes.Buffer
		tap.out, tap.err = &out, &errs
		tap.copy(strings.NewReader(run(goJSONArgs(args)...)))
		got, want := noise.ReplaceAllString(out.String(), "N"), noise.ReplaceAllString(run(args...), "N")
		if got != want {
			t.Errorf("go %v\n--- traced\n%s--- native\n%s", args, got, want)
		}
		if len(tap.runs) != 1 {
			t.Errorf("go %v: %d packages recorded", args, len(tap.runs))
		}
	}
}

func TestLongRunsListOnlySlowOrFailedTests(t *testing.T) {
	all := []TestTime{{"slow", 80, "ok"}, {"bad", 0.1, "FAIL"}}
	for range listAll {
		all = append(all, TestTime{"quick", 0.5, "ok"})
	}
	var r TestRun
	r.add(all)
	if r.N != listAll+2 || r.FastN != listAll || r.FastMS != 100 || len(r.Tests) != 2 {
		t.Errorf("%+v", r)
	}
	b, _ := json.Marshal(r.Tests)
	if string(b) != `[["slow",80,"ok"],["bad",0.1,"FAIL"]]` {
		t.Error(string(b))
	}
}

func TestARepoWithItsOwnRunnerKeepsIt(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "a", "b")
	_ = os.MkdirAll(filepath.Join(dir, ".cargo"), 0o755)
	_ = os.MkdirAll(sub, 0o755)
	if ownRunner(sub) {
		t.Skip("a parent of the temp dir sets a runner")
	}
	_ = os.WriteFile(filepath.Join(dir, ".cargo", "config.toml"), []byte("[target.x]\nrunner = \"q\"\n"), 0o644)
	if !ownRunner(sub) {
		t.Error("the repo's runner was not seen")
	}
}
