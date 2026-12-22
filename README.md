# claude-hook-fast

Fast Go hook binaries for Claude Code, Codex, and hearth-loom container runtimes.
Extracted from hearth-loom to be standalone and independently installable.

## Binaries

### `claude-hook-fast` (`tools/claude-hooks/`)
The flagship hook binary for Claude Code sessions. Multi-subcommand dispatcher replacing
slow Node.js/bash hooks to eliminate cold-start latency under loomie load.

Subcommands: `tmux-preparing`, `tmux-ready`, `tmux-notification`, `tmux-thinking`,
`plan-tracker`, `agent-heartbeat`, `feedback-collector`, `post-hearth-loom`,
`nbus-activity`, `nbus-session-start`, `nbus-stop`, `nbus-notification`,
`nbus-pre-compact`, `nbus-permission-request`, `nbus-message-display`,
`nbus-stop-failure`, `nbus-session-end`, `nbus-subagent-lifecycle`,
`register-with-hearth-loom`, `deregister`, `steering-poll`,
`cleanup-tmp`, `hardcoded-constants-guard`, `shader-hardcoded-ids-guard`,
`shader-compile-validator`, `flow`, `rules`, `coord-wake`, `coord-status`, `coord-stop-gate`

`coord-wake` (async+asyncRewake on PostToolUse and Notification idle_prompt) wakes an Orca
coordinator session on lane question/escalation/worker_done; `coord-status [--json]` prints
its lane ledger. Design: `docs/coordinator-inbox.md`. Kill switch `COORD_WAKE_DISABLE=1`.
`coord-wake` also applies standing orders (`docs/standing-orders.example.toml`: auto-reply or
suggest) and attaches a landing verdict to `worker_done`. `coord-stop-gate` (sync Stop hook)
blocks once per set of woken lane questions with no coordinator reply. Kill switch
`COORD_STOP_GATE_DISABLE=1`.

### `codex-hook` (`cmd/codex-hook/`)
Hook binary for Codex 0.149. It supports `SessionStart`, `Stop` (a `turn_end`,
not a terminal session), `SessionEnd`, `UserPromptSubmit`, `PreToolUse`,
`PostToolUse`, `PermissionRequest`, `PreCompact`, `PostCompact`, `SubagentStart`,
and `SubagentStop`. Copy [configs/codex-hooks.toml.example](configs/codex-hooks.toml.example)
into `~/.codex/config.toml`; keep the single absolute binary path in every block.

Codex hook input is fail-open. The producer records the root `session_id`, a
qualified `tmux:%N` or `zellij:<session>:<pane>` binding, and explicit child
`agent_id`/`agent_type`; subagents never claim the parent pane. Tool payloads are
redacted and bounded. A single detached, PID-starttime-validated lease worker
refreshes the root binding about every 30 seconds and exits on terminal cleanup,
stale parent, or six minutes without a hook refresh. Both hook binaries append
a buffered debug receipt before starting a detached bus worker. The worker
inherits that open file, fsyncs it, and sends the exact recorded envelope to
Redis. Rotation cannot make it sync a different file, and the receipt and Redis
event share one ID and timestamp even when the payload has no `event_id`.

Hook return acknowledges the append and worker launch, **not durable storage or
delivery**. A host crash before the worker syncs can lose the buffered receipt.
The mirror may also observe the append before that sync; this is a best-effort
telemetry backstop, not an acknowledged outbox. Receipt or worker-start errors
are logged without synchronous network/CLI fallback; a failed worker sync never
sends to Redis. A Redis failure leaves the synced receipt for the mirror.
This keeps slow disk flushes outside the interactive hook's timeout budget.
The six-minute timeout only bounds an idle lease worker; it is not evidence that a
Codex session ended. The deterministic unit test bounds in-process work, while
release validation should also use a real subprocess measurement (the current
50-hook historical host measurement was about 3.02 ms average; repeat it under
current host load rather than treating it as a latency guarantee).

Claude's `steering-poll` uses one 500 ms deadline for both response headers and
body, leaving headroom inside its configured 1 s hook timeout. An incomplete
response never advances the steering cursor.

`PreToolUse` additionally enforces the versioned worker-model policy in
[`internal/hooks/codexpolicy/worker-policy.json`](internal/hooks/codexpolicy/worker-policy.json).
Every Orca worker launch must name its agent; Codex workers must name exactly one
allowed model. Luna and Terra are directly allowed. Sol remains available for
exceptional work but requires the additional explicit launch prefix
`CODEX_ALLOW_SOL_WORKER=1`. Astra workers likewise require
`CODEX_ALLOW_ASTRA_WORKER=1`; this restriction applies to supervised Orca worker
launches, not ordinary primary Codex sessions. Unknown models, missing models,
duplicate model flags, and unacknowledged Astra or Sol launches are denied using
Codex's native `permissionDecision: deny` response. A missing installed policy uses the embedded
restrictive default; a malformed installed policy fails closed.

The managed host default is `gpt-6-astra`. The active agent implements and
validates work directly; independent Luna reviews and bounded MMX/Terra slices
are optional when their benefit outweighs handoff and review cost. Testability
or a cheaper available model alone is not a reason to delegate implementation.

Install or audit the host-wide Astra default, managed `~/.codex/AGENTS.md` policy,
data-driven worker allowlist, and enforcing hook with:

```bash
make install-codex-host-policy
make check-codex-host-policy
```

The installer preserves unrelated config and AGENTS content, migrates the prior
unmarked delegation contract, writes backups before replacement, updates files
atomically, and validates the resulting Codex config in the Make target.

### `agy-hook` (`cmd/agy-hook/`)
Go port of the Antigravity (agy) hook producer, behavior-identical to the
Python prototype at `~/.local/bin/agy-hook` (wired from
`~/.gemini/config/hooks.json`). Subcommands: `post-tool` (PostToolUse — emits
`tool_call` when a tool name is present, else `heartbeat`), `pre-invocation`
(PreInvocation — emits `started` only on the first invocation of a turn),
`stop` (Stop — emits `ended`, folding in an optional termination reason and/or
truncated error). Publishes `bus.agent.activity.v1` / `agent.session.v1` via
the same `internal/hooks/nbuspub` package codex-hook uses; every subcommand
prints `{}` and exits 0 no matter what, matching the three hook contracts
(`PostToolUse` expects `{}`, `PreInvocation` treats `{}` as "no injected
steps", `Stop` treats `{}` as default termination).

`make install-agy-hook` installs to `~/.local/bin/agy-hook-go` — **not**
`agy-hook`, so it never shadows the live Python script. Switching over is a
one-line edit to `~/.gemini/config/hooks.json`'s `nervous-bus-telemetry`
block, replacing `~/.local/bin/agy-hook` with `~/.local/bin/agy-hook-go` in
all three `command` fields, done only after review.

### `hearth-loom-hook` (`cmd/hearth-loom-hook/`)
In-container HTTP-push observability shim used inside hearth-loom dispatch containers.
Handles Claude Code and opencode hook events, POSTing to the hearth-loom gateway.

### `claude-steward` (`cmd/claude-steward/`)
Rate-limit-aware session budget steward. Watches the 5-hour subscription window,
tracks per-session context utilization and burn rate, and compacts idle-but-relevant
sessions under budget pressure so they survive rate-limit droughts in a resumable,
cache-cheap state. Also surfaces lingering subagents to the operator for triage.

Phases (opt-in via flags on one binary):
- **Phase 0** (observer): ledger + budget metrics only, no actuation
- **Phase 1** (advisory): rules-engine warnings on fan-out under pressure
- **Phase 2** (actuation): compacts idle sessions via tmux; gating on new dispatch
- **Phase 3** (hardening): blocks fan-out in CRITICAL state; PTY socket fallback

Key files:
- `~/.claude/steward/budget.json` — public contract: utilization, burn rate, per-session context, eligibility
- `~/.claude/steward/gate.json` — rules engine input: budget state for `Agent|Task|Workflow` gating
- `~/.claude/steward/actions.jsonl` — audit log of all actuation decisions
- `~/.claude/steward/pause` — kill switch: `touch` to halt all actuation
- `~/.claude/steward/ignore/<session_id>` — per-session opt-out from compaction

Reference implementation: `tools/steward.py` (stdlib Python, ~300 lines; policy prototyping).
Test: `python3 tools/steward.py --selftest`.

Build and install: `make install-steward`.

See `docs/design-budget-steward.md` for the full design, signal inventory, policy, and rollout ladder.

### `buildtrace` (`cmd/buildtrace/`, `internal/buildtrace/`)
Host-wide build and test measurement. Stdlib only, no dependency on the rest of this
repo, so it can move to a shared-tooling home.

- `buildtrace exec [--tool T] [--verb V] -- <tool> args` forks the tool, reads identity
  while it runs, waits with `wait4` and appends one JSON line (tool, verb, wall, user and
  system CPU, max RSS, exit or signal, cwd, git checkout and canonical repo, who ran it,
  sccache delta for cargo) to `~/data2/buildtrace/spool/runs-YYYY-MM-DD.jsonl` with
  O_APPEND. No network and no subprocess on the hot path.
- Installed under a tool's name (`make install-buildtrace` copies it to `go`, `make`,
  `npm`, `pytest`, `python3`, `python`, `blender` in `~/.local/bin`) it runs as a shim:
  it finds the next tool of that name on PATH and traces it. Calls that are not builds
  (`go env`, `go list`, `python3 script.py`, GUI `blender`) exec the tool directly.
- The tool keeps its stdin, tty, env (plus `BUILDTRACE_RUN`, the run id nested runs
  record as `parent`), exit code and signals. Forwarded: TERM, HUP, INT and QUIT (when
  not from the terminal), USR1, USR2, ALRM. A tool killed by a signal kills the wrapper
  by the same signal. A SIGKILLed wrapper takes the tool down (Pdeathsig).
- Safety: if the spool cannot be opened, or anything panics before the tool starts, the
  tool is exec'd untraced. A failure after the start only loses the record.
  Kill switches: `BUILDTRACE_OFF=1`, or a file `~/data2/buildtrace/off`.
- The shim holds a headless Blender until the box has memory for it (`admit.go`). It
  predicts the peak as the largest of the last 10 runs of the same script and repo in
  the spool (under 1 GB starts at once, unknown counts as 3 GB), and admits when
  MemAvailable covers it plus a reserve and what running jobs have not yet touched.
  Waiters go in order; a small job may pass a large one for 2 minutes. When no admitted
  job is running, the first waiter starts after 30 s. After 15 minutes the waiters start
  anyway, one at a time: the next once the last has reached its predicted peak or ended,
  or after 60 s. Ten waiters are all running within 25.5 minutes. A job whose caller holds
  `gpu.lock` (or `$GPU_LOCK`) is counted but never held. It never refuses or kills, and any
  fault starts the tool.
  Interactive Blender and Blender inside an admitted job (or `FORGE_ADMITTED`) never
  wait. Off: `BUILDTRACE_ADMIT_OFF=1`, or a file `~/data2/buildtrace/admit-off`.
  Dials: `BUILDTRACE_ADMIT_RESERVE_MB` (4096), `BUILDTRACE_ADMIT_LIMIT_MB` (most that
  admitted jobs may hold together; unset), `BUILDTRACE_ADMIT_MAX_WAIT` (15m),
  `BUILDTRACE_ADMIT_GAP` (60s), `BUILDTRACE_ADMIT_IDLE` (30s),
  `BUILDTRACE_ADMIT_PATIENCE` (2m), `BUILDTRACE_ADMIT_POLL` (3s). State is in
  `~/data2/buildtrace/admit/`. Each record carries `admit.wait_s`, and
  `buildtrace query` totals it under `admission`.
- `buildtrace publish` reads the spool from its cursor, adds the HEAD tree hash and the
  cargo-pool decision (`~/data2/cargo-build/events.jsonl`, joined on pid), and pipes
  batches of 200 to `nervous publish-batch bus.build.run.v1`, plus one
  `bus.build.summary.v1` (the 24 h query) per run with new data or every 15 minutes.
  The nervous-bus adapter `adapters/buildtrace` runs it on a user timer.
- `buildtrace query [--since 24h] [--repo R] [--runs]` prints totals per repo and
  worktree, slowest verbs, cache hit rates and who builds most, as JSON.

Tests: `go test ./internal/buildtrace` (exit codes, signals, stdio, broken spool,
worktree identity for a bare repo and a clone, publisher batching).

## Build

```bash
# All binaries
go build ./...

# Flagship (release strip)
go build -trimpath -ldflags='-s -w' -o /tmp/claude-hook-fast ./tools/claude-hooks/

# Other binaries
go build -trimpath -ldflags='-s -w' -o /tmp/codex-hook ./cmd/codex-hook/
go build -trimpath -ldflags='-s -w' -o /tmp/hearth-loom-hook ./cmd/hearth-loom-hook/
```

## Install

```bash
# Install claude-hook-fast to ~/.local/bin
go build -trimpath -ldflags='-s -w' -o ~/.local/bin/claude-hook-fast ./tools/claude-hooks/

# Install codex-hook to PATH
go build -trimpath -ldflags='-s -w' -o ~/.local/bin/codex-hook ./cmd/codex-hook/
```

## Tests

```bash
go test ./...
```

## Shared packages

The `internal/hooks/` packages are shared across all three binaries:

- `internal/hooks/client` — keepalive HTTP client tuned for hook latency
- `internal/hooks/event` — Claude Code / opencode stdin JSON parsing
- `internal/hooks/hooklog` — fire-and-forget diagnostic log writer
- `internal/hooks/nbuspub` — shells out to `nervous publish` for bus events
- `internal/hooks/project` — CWD → canonical (project, worktree) resolver

**Note**: `internal/hooks/nbuspub` and `internal/hooks/project` are also imported by
the hearth-loom main binary (`cmd/hearth-loom/triage.go` and `cmd/hearth-loom/codex_hook.go`).
This means hearth-loom currently contains COPIES of those packages. A future cleanup
could invert the dependency (hearth-loom imports this module), but that requires a
published release or local `replace` directive.

## Requirements

- Go 1.26+
- `nervous` CLI on PATH (for nbus-* subcommands; silently no-ops if absent)
- hearth-loom gateway at `$HEARTH_LOOM_GATEWAY_URL` or `http://127.0.0.1:5908`
  (for `hearth-loom-hook` and `codex-hook`; silently no-ops if unreachable)
