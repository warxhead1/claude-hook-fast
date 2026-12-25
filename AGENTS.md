# claude-hook-fast

Go hook binaries that every live Claude Code and Codex session on this machine runs. A bad install breaks all of them at once.

## Commands

```bash
go test ./...                       # the gate. There is no CI workflow in this repo
go test ./tools/claude-hooks -run <Name>
make install                        # tests, then atomically replaces claude-hook-fast and codex-hook
make install-buildtrace             # buildtrace, plus its shims for go, make, npm, pytest, python and blender
make install-steward
make install-codex-host-policy
echo '<hook json>' | claude-hook-fast <subcommand>; echo $?       # try a hook by hand
```

`make install` keeps the previous binary as `~/.local/bin/<name>.bak-<timestamp>`. To roll back, rename that file over the live one.

## Rules

- **Never `cp` over an installed binary.** A session may be running it. The make targets build beside it and rename.
- **Land first, then install from the landed commit**, so that the live binary always matches `main`.
- **Exit 2 blocks the tool call.** Use it only for a deliberate block. A hook that fails, times out or meets an unknown subcommand must fail open with exit 0.
- **Install the binary before you wire a new subcommand** into `~/.claude/settings.json`.
- **Leave through `hookExit`, not `os.Exit`.** It records the timing and the trace.
- **Hooks run on every tool call.** Keep network and subprocess work off the hot path: append locally, and detach the rest.
- **A block message names the sanctioned way to do the work.** Most guards also have a `<NAME>_DISABLE=1` switch.
- **Prefer a rule to Go code.** The `rules` engine reads `~/.claude/hook-rules.json`, then the project's `.claude/hook-rules.json`, on every call, so a new rule needs no install. Its schema is at the top of `tools/claude-hooks/cmd_rules.go`.
- **Rule ids in `internal/hooks/shellguard/shellguard.go` match the ones in `hook-rules.json`.** Change both together.
- **A new or changed bus field updates `docs/emitted-signals.md`**, and its schema lands in nervous-bus first.
- **`buildtrace` may delay a heavy job. It never refuses or kills one.** `BUILDTRACE_OFF=1` turns it off for a run.

## Where things are

| Path | What |
|---|---|
| `tools/claude-hooks/` | `claude-hook-fast`: one `cmd_<name>.go` per subcommand, routed in `main.go` |
| `cmd/codex-hook/`, `cmd/agy-hook/` | hooks for the other agents. `cmd/hearth-loom-hook/` served hearth-loom, which is retired |
| `cmd/buildtrace/`, `internal/buildtrace/` | build and test measurement, and the queue for heavy jobs |
| `cmd/claude-steward/`, `internal/steward/` | token-budget daemon. `touch ~/.claude/steward/pause` stops it acting |
| `internal/hooks/` | shared packages: bus publishing, hook log, transcript reading, shell guards |
| `docs/coordinator-inbox.md` | how `coord-wake` and `coord-stop-gate` work |

`README.md` describes each binary in full.
