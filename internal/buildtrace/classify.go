package buildtrace

import (
	"path/filepath"
	"strings"
)

// goTraced are the go subcommands worth a record. The rest (env, list, version)
// run constantly from gopls and shell rc files and pass straight through.
var goTraced = map[string]bool{"build": true, "test": true, "run": true, "install": true,
	"vet": true, "generate": true, "mod": true, "work": true, "tool": true, "get": true}

var npmQuiet = map[string]bool{"": true, "-v": true, "--version": true, "help": true, "config": true,
	"view": true, "prefix": true, "root": true, "bin": true, "whoami": true, "ls": true, "list": true,
	"outdated": true, "completion": true}

// classify names the tool and verb for a call, the directory it builds in when
// a flag moves it (make -C, go -C), and whether it is traced at all.
func classify(name string, args []string) (tool, verb, dir string, traced bool) {
	tool = name
	switch name {
	case "go":
		dir, rest := takeDir(args, "-C")
		verb = firstWord(rest)
		return tool, verb, dir, goTraced[verb]
	case "cargo":
		v := firstWord(args)
		if strings.HasPrefix(v, "+") && len(args) > 1 {
			v = firstWord(args[1:])
		}
		return tool, v, "", v != "" && v != "version" && v != "--version"
	case "make", "gmake":
		dir, rest := takeDir(args, "-C", "--directory")
		var targets []string
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			switch {
			case a == "-f" || a == "--file" || a == "-j" || a == "-l" || a == "-o" || a == "-W" || a == "-I":
				if a == "-j" || a == "-l" {
					if i+1 < len(rest) && isNum(rest[i+1]) {
						i++
					}
				} else {
					i++
				}
			case strings.HasPrefix(a, "-"), strings.Contains(a, "="):
			default:
				targets = append(targets, a)
			}
		}
		if len(targets) == 0 {
			verb = "(default)"
		} else {
			verb = strings.Join(targets, " ")
		}
		for _, a := range rest {
			if a == "-v" || a == "--version" || a == "-n" || a == "--dry-run" || a == "-p" {
				return "make", verb, dir, false
			}
		}
		return "make", verb, dir, true
	case "npm", "pnpm":
		v := firstWord(args)
		if npmQuiet[v] {
			return tool, v, "", false
		}
		if v == "run" || v == "run-script" {
			if s := firstWord(args[indexOf(args, v)+1:]); s != "" {
				v = "run:" + s
			}
		}
		return tool, v, "", true
	case "npx":
		return tool, firstWord(args), "", len(args) > 0
	case "pytest", "py.test":
		return "pytest", "pytest", "", true
	case "python", "python3", "python3.11", "python3.12", "python3.13", "python3.14":
		for i, a := range args {
			if a == "-m" && i+1 < len(args) {
				if m := args[i+1]; m == "pytest" || m == "py.test" {
					return "pytest", "pytest", "", true
				}
				break
			}
			if !strings.HasPrefix(a, "-") || a == "-c" || a == "-" {
				break
			}
		}
		return tool, "", "", false
	case "blender", "blender-lts":
		bg := false
		for i, a := range args {
			if a == "-b" || a == "--background" {
				bg = true
			}
			if (a == "-P" || a == "--python") && i+1 < len(args) {
				verb = "python:" + filepath.Base(args[i+1])
			}
		}
		if verb == "" {
			verb = "background"
		}
		return "blender", verb, "", bg
	case "hearth-build":
		return tool, firstWord(args), "", true
	}
	if strings.HasSuffix(name, ".sh") || strings.Contains(name, "gate") {
		v := strings.TrimSuffix(name, ".sh")
		if w := firstWord(args); w != "" {
			v += " " + w
		}
		return name, v, "", true
	}
	return tool, firstWord(args), "", true
}

func firstWord(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

func indexOf(args []string, s string) int {
	for i, a := range args {
		if a == s {
			return i
		}
	}
	return len(args) - 1
}

// takeDir removes a directory flag (`-C dir`, `-Cdir`, `--directory=dir`) and returns its value.
func takeDir(args []string, flags ...string) (string, []string) {
	for i, a := range args {
		for _, f := range flags {
			if a == f && i+1 < len(args) {
				return args[i+1], append(append([]string{}, args[:i]...), args[i+2:]...)
			}
			if strings.HasPrefix(a, f+"=") {
				return a[len(f)+1:], append(append([]string{}, args[:i]...), args[i+1:]...)
			}
			if len(f) == 2 && strings.HasPrefix(a, f) && len(a) > 2 {
				return a[2:], append(append([]string{}, args[:i]...), args[i+1:]...)
			}
		}
	}
	return "", args
}

func isNum(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}
