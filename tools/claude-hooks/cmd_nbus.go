// cmd_nbus.go — Go replacements for the bash nbus-publish scaffolding
// under ~/.claude/hooks/*/nbus-publish.sh and zzy-nbus-activity.sh.
//
// Subcommands:
//
//	nbus-activity       — global PostToolUse → bus.agent.activity.v1
//	                       (replaces post-tool-use/zzy-nbus-activity.sh)
//	nbus-session-start  — SessionStart → agent.session (event=started)
//	                       (replaces session-start/nbus-publish.sh)
//	nbus-stop           — Stop turn-end → agent.session (event=turn_end)
//	nbus-notification   — Notification → agent.session (event=notification)
//	nbus-pre-compact    — PreCompact → agent.session (event=compact)
//	register-with-hearth-loom — SessionStart CCM register
//	                       (replaces session-start/register-with-hearth-loom.sh)
//	deregister          — Stop / SubagentStop → daemon hook endpoint
//	                       (replaces the staged-but-undeployed
//	                        zzy-deregister-subagent-stop.sh)
//	steering-poll       — PreToolUse one-shot pull of pending steering
//	                       commands addressed to this session. SCAFFOLDING
//	                       only — the receive-side endpoint lands in a
//	                       follow-up bead; for now the call is best-effort
//	                       and logs "no commands" when the endpoint 404s.
//
// All emissions stamp `project: <canonical>` and `worktree: <wt>` plus
// a `display: "<canonical> [<wt>]"` field, per the operator's
// rendering preference. ResolveProject (internal/hooks/project) handles
// the worktree → canonical mapping.
//
// FAF discipline: every subcommand swallows errors and exits 0. Logs
// land in ~/.claude/hooks/log/hearth-loom-host-hook.log via hooklog.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/warxhead1/claude-hook-fast/internal/hooks/client"
	"github.com/warxhead1/claude-hook-fast/internal/hooks/event"
	"github.com/warxhead1/claude-hook-fast/internal/hooks/hooklog"
	"github.com/warxhead1/claude-hook-fast/internal/hooks/nbuspub"
	"github.com/warxhead1/claude-hook-fast/internal/hooks/project"
	"github.com/warxhead1/claude-hook-fast/internal/hooks/transcript"
)

// execCmd is a thin alias so the linter's G204 check sees a typed
// wrapper rather than a bare os/exec.Command call.
func execCmd(name string, args ...string) *osexec.Cmd {
	return osexec.Command(name, args...) //nolint:gosec
}

const (
	hearthLoomDefaultURL = "http://127.0.0.1:5908"

	chanAgentActivity = "bus.agent.activity.v1"
	chanAgentSession  = "agent.session.v1"

	stdinCapBytes = 1 << 20
)

// readStdinForHook caps stdin and returns (parsed input, raw bytes).
// Returns (zero HookInput, nil) on read failure — callers should
// silently exit when the result is empty.
func readStdinForHook() (event.HookInput, []byte) {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, stdinCapBytes))
	if err != nil {
		return event.HookInput{}, nil
	}
	return event.Parse(raw), raw
}

// hearthLoomURL returns $HEARTH_LOOM_URL or the default.
func hearthLoomURL() string {
	if v := strings.TrimSpace(os.Getenv("HEARTH_LOOM_URL")); v != "" {
		return v
	}
	return hearthLoomDefaultURL
}

// baseEnvelope builds the project/worktree/display fields every nbus
// emission carries. Returns the canonical project for callers that
// also need the NERVOUS_SOURCE override.
func baseEnvelope(in event.HookInput, eventName, agentKind string) (map[string]any, string) {
	can, wt := project.Resolve(in.EffectiveCWD())
	env := map[string]any{
		"ts":                 time.Now().UTC().Format(time.RFC3339Nano),
		"event":              eventName,
		"agent":              "claude-code",
		"agent_kind":         agentKind,
		"agent_id":           in.SessionID,
		"session_id":         in.SessionID,
		"conversation_id":    in.ConversationID(),
		"project":            can,
		"worktree":           wt,
		"display":            project.Display(can, wt),
		"cwd":                in.EffectiveCWD(),
		"pane_id_qualified":  event.PaneIDQualified(),
		"transcript_path":    in.TranscriptPath,
		"source_kind":        in.Source,
		"parent_tool_use_id": in.ParentToolUseID,
	}
	// Orca injects ORCA_HISTFILE into every PTY it spawns; a session running
	// under one is orchestrator-managed, and consumers (hearth) suppress
	// per-agent stop notifications for it (schema field managed_by).
	if os.Getenv("ORCA_HISTFILE") != "" || event.OrcaTerminalHandle() != "" {
		env["managed_by"] = "orca"
	}
	if in.IsSubagent() {
		stampSubagentJoin(env, in)
	}
	return env, can
}

// nbusPublish is the detached publisher; tests replace it to capture payloads.
var nbusPublish = nbuspub.PublishAsync

// publishNbusEnvelope drops empty values (mirrors the bash
// `with_entries(select(.value != "" and .value != null))`) and hands
// off to a detached publish worker — the hook never waits on nervous.
func publishNbusEnvelope(channel string, env map[string]any, sourceProject string) {
	for k, v := range env {
		switch vv := v.(type) {
		case string:
			if vv == "" {
				delete(env, k)
			}
		case nil:
			delete(env, k)
		}
	}
	body, err := json.Marshal(env)
	if err != nil {
		hooklog.Writef("nbus marshal %s: %v", channel, err)
		return
	}
	_ = nbusPublish(channel, nbuspub.SourceTag(sourceProject), string(body))
}

// cmdNbusActivity replaces zzy-nbus-activity.sh — PostToolUse → bus.agent.activity.v1.
// Grep/Glob are emitted (as read touches) without tool output or token fields.
//
// Enrichment (additive, all fields optional so existing consumers are unaffected):
//   - tool_use_id        — stable tool-invocation ID (from hook stdin, Claude Code ~2.0+)
//   - tool_is_error      — bool: true when the tool returned an error result
//   - tool_error_type    — short error label extracted from tool_response when tool_is_error
//   - input_tokens       — API call input token count (from transcript tail)
//   - output_tokens      — API call output token count (from transcript tail)
//   - cache_read_tokens  — cache-read input tokens (from transcript tail)
//   - cache_write_tokens — cache-creation input tokens (from transcript tail)
//   - model              — model id (from transcript tail, e.g. "claude-sonnet-4-6")
//
// Token fields are emitted as integers when non-zero, omitted when zero or
// unavailable (transcript unreadable, stale, pre-Claude Code 1.0.84).
// Cost is intentionally NOT computed here — that belongs downstream.
func cmdNbusActivity() {
	in, _ := readStdinForHook()
	if in.ToolName == "" {
		return
	}
	env, can := buildActivityEnvelope(in)
	searchTool := in.ToolName == "Grep" || in.ToolName == "Glob"

	// --- Enrichment block ---

	// tool_use_id: stable per-invocation ID, present in Claude Code ~2.0+ stdin.
	if in.ToolUseID != "" {
		env["tool_use_id"] = in.ToolUseID
	}

	// tool_is_error + tool_error_type: structured outcome for failure detection.
	// PostToolUse fires only on success, so a failed call reaches the bus only
	// when this handler is also wired to PostToolUseFailure.
	failed := isToolFailure(in)
	switch {
	case failed:
		env["tool_is_error"] = true
		env["tool_error_type"] = failureErrorType(in)
	case in.ToolIsError:
		env["tool_is_error"] = true
		if errType := extractToolErrorType(in.ToolResponse); errType != "" {
			env["tool_error_type"] = errType
		}
	}
	if in.DurationMS > 0 {
		env["duration_ms"] = int64(in.DurationMS)
	}

	// Token usage: cheap tail-read of the transcript (last 8 KB only).
	// Falls through silently if the transcript is unavailable or stale.
	if in.TranscriptPath != "" && !searchTool {
		if u := transcript.LatestUsage(in.TranscriptPath); !u.IsZero() {
			env["input_tokens"] = u.InputTokens
			env["output_tokens"] = u.OutputTokens
			if u.CacheReadInputTokens > 0 {
				env["cache_read_tokens"] = u.CacheReadInputTokens
			}
			if u.CacheCreationInputTokens > 0 {
				env["cache_write_tokens"] = u.CacheCreationInputTokens
			}
			if u.Model != "" {
				env["model"] = u.Model
			}
		}
	}

	publishNbusEnvelope(chanAgentActivity, env, can)

	// A failed call has no tool_response: nothing to join, scan or answer.
	if failed {
		return
	}
	handleAgentToolReturn(in)
	scanTranscriptNotifications(in)

	// AskUserQuestion answered: PostToolUse fires for it (confirmed empirically)
	// and the result carries the user's selection in tool_response.answers as
	// {question: chosen_label}. Emit a grounded question.responded.v1 keyed by
	// the same tool_use_id the ask used, so hearth dismisses the exact in-app
	// card with the real choice — no activity heuristics, no transcript polling.
	if in.ToolName == "AskUserQuestion" {
		var answers []string
		qaMap := map[string]string{}
		var m map[string]any
		if err := json.Unmarshal(in.ToolResponse, &m); err == nil {
			if a, ok := m["answers"].(map[string]any); ok {
				for q, v := range a {
					if s, ok := v.(string); ok && s != "" {
						answers = append(answers, s)
						qaMap[q] = s
					}
				}
			}
		}
		renv := map[string]any{
			"correlation_id":      in.ToolUseID,
			"session_id":          in.SessionID,
			"answers":             answers,
			"answers_by_question": qaMap,
			"answered_by":         "terminal",
			"ts":                  time.Now().UTC().Format(time.RFC3339Nano),
		}
		publishNbusEnvelope(chanSessionQuestionResponded, renv, can)
	}
}

// buildActivityEnvelope assembles the tool-derived part of an activity event.
// resources is computed from the full tool input, independent of the bounded
// tool_summary. Grep/Glob carry no tool_response_summary: their output is
// match bodies, not metadata.
func buildActivityEnvelope(in event.HookInput) (map[string]any, string) {
	env, can := baseEnvelope(in, "tool_call", in.AgentKind())
	env["tool_name"] = in.ToolName
	env["tool_summary"] = boundToolSummary(in.ToolName, in.ToolInput)
	if in.ToolName != "Grep" && in.ToolName != "Glob" {
		env["tool_response_summary"] = activityResponseSummary(in)
	}
	if res := extractResources(in.ToolName, in.EffectiveCWD(), in.ToolInput); len(res) > 0 {
		env["resources"] = res
	}
	return env, can
}

// extractToolErrorType returns a short label from a tool_response error payload.
// Claude Code wraps tool errors as {"type":"tool_result","is_error":true,"content":"..."}.
// We look for a type-discriminator or fall back to "error". Returns "" when the
// response is not parseable as an error.
func extractToolErrorType(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	// Prefer an explicit "type" field if present and non-empty.
	if t, ok := m["type"].(string); ok && t != "" && t != "tool_result" && verbChars.MatchString(t) {
		return t
	}
	// Fall back to "error" as a generic label.
	return "error"
}

func cmdNbusSessionStart() {
	in, _ := readStdinForHook()
	// Persist session ID to ~/.hearth-loom/active-session-id so hearth-loom
	// CLI commands (loomie spawn/tree) automatically know the orchestrator
	// session without requiring HEARTH_LOOM_SESSION_ID to be set in the env.
	if in.SessionID != "" {
		path := filepath.Join(os.Getenv("HOME"), ".hearth-loom", "active-session-id")
		_ = os.WriteFile(path, []byte(in.SessionID), 0644)
		hooklog.Writef("nbus-session-start: wrote active-session-id=%s", in.SessionID)

		// Write the real context file so pane_to_jsonl_index() can find this
		// session even when running in headless/print mode (-p flag), where
		// the statusLine hook never fires and the pending-* file never gets
		// upgraded to a real context file.
		if tmuxPane := os.Getenv("TMUX_PANE"); tmuxPane != "" {
			xdg := os.Getenv("XDG_RUNTIME_DIR")
			if xdg == "" {
				xdg = fmt.Sprintf("/run/user/%d", os.Getuid())
			}
			ctxDir := filepath.Join(xdg, "hearth", "context")
			_ = os.MkdirAll(ctxDir, 0755)
			ctxPayload, _ := json.Marshal(map[string]any{
				"currentContext": 0,
				"tmux_pane":      tmuxPane,
				"zellij_pane_id": nil,
				"pid":            os.Getpid(),
			})
			ctxPath := filepath.Join(ctxDir, "claude-context-"+in.SessionID+".json")
			if err := os.WriteFile(ctxPath, ctxPayload, 0644); err == nil {
				hooklog.Writef("nbus-session-start: wrote context file for %s pane=%s", in.SessionID, tmuxPane)
			}
		}
	}
	emitSessionLifecycleFromInput(in, "started")
}

func cmdNbusStop() {
	in, _ := readStdinForHook()
	// A headless run (claude -p) has no one at the prompt. Its turn_end
	// became a Hearth "finished, awaiting input" card for every scripted
	// call, so it is not published.
	if !event.IsHeadless() {
		emitSessionLifecycleFromInput(in, "turn_end")
	}
	scanTranscriptNotifications(in)
	maybeHarvestOnStop(in)
}

// harvestCursorPath returns the path to the cursor file tracking the last
// Stop-triggered kb harvest for a session. Separate directory from
// steeringCursorPath (~/.hearth-loom/steering-cursor/) — different
// semantics (wall-clock gate vs a "since" pull cursor) — so the two
// features can't collide by keying on the same session id.
func harvestCursorPath(sessionID string) string {
	home := os.Getenv("HOME")
	return filepath.Join(home, ".hearth-loom", "harvest-cursor", sessionID)
}

// harvestStopMinInterval bounds how often a Stop event may trigger a kb
// harvest for the same session. kb harvest today only fires from
// cmdNbusPreCompact — during a long uncompacted stretch (observed: a real
// session ran 5,726 JSONL lines / 3 days with zero compaction) nothing gets
// harvested until the next compaction, or never if the session ends first.
// Stop fires on every turn end, so gating it at this interval closes that
// gap without harvesting on every single turn.
const harvestStopMinInterval = 15 * time.Minute

// maybeHarvestOnStop fires a detached, best-effort `kb harvest` for the
// session's transcript when enough wall-clock time has passed since the
// last Stop-triggered harvest for this session. Detached (Start, not
// Run/Wait) so this never adds latency to the Stop hook chain
// (tmux-ready → brain-session-summary.js → nbus-stop → cleanup-tmp) — the
// harvest child process outlives this hook invocation.
func maybeHarvestOnStop(in event.HookInput) {
	if in.SessionID == "" || in.TranscriptPath == "" {
		return
	}

	cursorPath := harvestCursorPath(in.SessionID)
	if data, err := os.ReadFile(cursorPath); err == nil {
		var lastNano int64
		if json.Unmarshal(data, &lastNano) == nil && lastNano > 0 {
			if time.Since(time.Unix(0, lastNano)) < harvestStopMinInterval {
				return
			}
		}
	}

	spec := resolveKbHarvest(in)
	if spec.Binary == "" {
		return
	}
	// Stop-triggered harvest is a pure vault side-effect — no --stdout
	// injection (that's PreCompact's job, where the digest is meant to be
	// read back into context).
	spec.Args = stripFlag(spec.Args, "--stdout")

	if !startDetached(spec.Binary, spec.Args) {
		return
	}

	// Advance the cursor optimistically; kb harvest is idempotent
	// (content_hash dedup) so a spurious "already harvested" on the very
	// next Stop is harmless — worst case we wait one more interval.
	now := time.Now().UnixNano()
	_ = os.MkdirAll(filepath.Dir(cursorPath), 0755)
	if b, err := json.Marshal(now); err == nil {
		_ = os.WriteFile(cursorPath, b, 0644)
	}
}

// stripFlag removes a bare (non-valued) flag from an args slice.
func stripFlag(args []string, flag string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a == flag {
			continue
		}
		out = append(out, a)
	}
	return out
}

// startDetached launches bin with args as a detached child (new session,
// via Setsid) and returns immediately without waiting, so the child
// survives this hook process exiting. Best-effort: any Start() error is
// swallowed after logging.
func startDetached(bin string, args []string) bool {
	cmd := osexec.Command(bin, args...) //nolint:gosec
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Env = append(os.Environ(), "NERVOUS_BUS_LIVE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		hooklog.Writef("nbus-stop: kb harvest start error: %v", err)
		return false
	}
	return true
}
func cmdNbusNotification() { emitSessionLifecycle("notification") }

// kbHarvestSpec holds the resolved binary path and argument slice for a kb
// harvest invocation. An empty Binary means "no harvest" (skip silently).
type kbHarvestSpec struct {
	Binary string
	Args   []string
}

// resolveKbHarvest returns the spec for harvesting a compaction transcript
// into the kb knowledge vault. Returns zero spec (empty Binary) when the
// kb binary cannot be found or TranscriptPath is empty — callers skip
// silently in that case.
//
// Binary resolution order:
//  1. $HOME/.local/bin/kb
//  2. kb on PATH
func resolveKbHarvest(in event.HookInput) kbHarvestSpec {
	if in.TranscriptPath == "" {
		return kbHarvestSpec{}
	}

	// Prefer the canonical install location.
	home := os.Getenv("HOME")
	if home != "" {
		candidate := filepath.Join(home, ".local", "bin", "kb")
		if _, err := os.Stat(candidate); err == nil {
			return kbHarvestSpec{
				Binary: candidate,
				Args: []string{
					"harvest",
					"--transcript", in.TranscriptPath,
					"--session", in.SessionID,
					"--stdout",
					"--max-tokens", "2000",
				},
			}
		}
	}

	// Fall back to PATH lookup.
	if bin, err := osexec.LookPath("kb"); err == nil { //nolint:gosec
		return kbHarvestSpec{
			Binary: bin,
			Args: []string{
				"harvest",
				"--transcript", in.TranscriptPath,
				"--session", in.SessionID,
				"--stdout",
				"--max-tokens", "2000",
			},
		}
	}

	return kbHarvestSpec{}
}

// runKbHarvest executes the kb harvest command described by spec, captures
// its stdout, and writes it to out (the hook's own stdout — injection
// mechanism). The execution is bounded by an 8-second context timeout.
// All errors are swallowed per FAF discipline; on failure nothing is
// written to out to avoid injecting partial garbage. Returns the captured
// digest bytes (nil on failure/empty) so callers can also inspect it, e.g.
// for the auto-landmark decision-phrase scan.
func runKbHarvest(spec kbHarvestSpec, out io.Writer) []byte {
	if spec.Binary == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	cmd := osexec.CommandContext(ctx, spec.Binary, spec.Args...) //nolint:gosec
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = io.Discard
	// kb's bus publisher is gated behind NERVOUS_BUS_LIVE (off by default,
	// to keep `cargo test` runs quiet) — hook-triggered harvests are real
	// session activity, not test noise, so opt them in explicitly.
	cmd.Env = append(os.Environ(), "NERVOUS_BUS_LIVE=1")

	if err := cmd.Run(); err != nil {
		hooklog.Writef("nbus-pre-compact: kb harvest error: %v", err)
		return nil
	}

	if buf.Len() == 0 {
		return nil
	}
	if _, err := io.Copy(out, &buf); err != nil {
		hooklog.Writef("nbus-pre-compact: kb harvest stdout copy error: %v", err)
	}
	return buf.Bytes()
}

// decisionPhraseRe matches sentence-starting decision-shaped language —
// the same shape a CLAUDE.md hardline convention uses ("we should X",
// "never Y", "always Z", "decided to Q"). Anchored at line start (harvest
// digest lines are one ask/outcome/commit per line, see assemble_body in
// kb's harvest.rs) to avoid matching mid-sentence noise like "...has never
// been tested".
var decisionPhraseRe = regexp.MustCompile(`(?im)^(?:[-*>]\s*)?(?:we (?:should|must|will) |never |always |decided to |decision: )([^\n.]{10,200})`)

// maxAutoLandmarksPerCompact bounds the auto-landmark blast radius per
// PreCompact event — this is a cheap unvetted capture, not a substitute
// for `kb save-finding`'s human/agent-judged pillar classification.
const maxAutoLandmarksPerCompact = 3

// autoLandmarkFromDigest scans a kb-harvest digest for decision-shaped
// sentences and calls `kb landmark` (default confidence 0.3, tagged
// auto-landmark) for each — the automated half of session-time
// idea/brainstorm curation. `kb save-finding` stays manual: pillar
// classification needs judgment a regex can't make. Detached + capped +
// deduped; every error swallowed (FAF discipline, matches runKbHarvest).
func autoLandmarkFromDigest(spec kbHarvestSpec, in event.HookInput, digest []byte) {
	if len(digest) == 0 || spec.Binary == "" {
		return
	}
	matches := decisionPhraseRe.FindAllStringSubmatch(string(digest), -1)
	if len(matches) == 0 {
		return
	}

	can, _ := project.Resolve(in.EffectiveCWD())
	seen := make(map[string]bool, len(matches))
	count := 0
	for _, m := range matches {
		if count >= maxAutoLandmarksPerCompact {
			break
		}
		title := strings.TrimSpace(m[1])
		if title == "" || seen[title] {
			continue
		}
		seen[title] = true
		count++

		args := []string{"landmark", title, "--project", can, "--tags", "auto-landmark,precompact"}
		if !startDetached(spec.Binary, args) {
			return
		}
	}
}

func cmdNbusPreCompact() {
	// Read stdin exactly once so both the bus emit and the harvest can use it.
	in, _ := readStdinForHook()
	emitSessionLifecycleFromInput(in, "compact")

	// Resolve and run kb harvest. The spec is a pure function of in so it
	// can be tested without spawning the real binary. runKbHarvest writes
	// the digest to os.Stdout — injected into the post-compact context —
	// and returns it so the auto-landmark scan can inspect the same text.
	spec := resolveKbHarvest(in)
	if spec.Binary == "" {
		if in.TranscriptPath != "" {
			hooklog.Writef("nbus-pre-compact: kb binary not found, skipping harvest")
		}
		return
	}
	digest := runKbHarvest(spec, os.Stdout)
	autoLandmarkFromDigest(spec, in, digest)
}

// emitSessionLifecycle is the agent.session emitter the bash
// lib/nbus-publish.sh used to do. Single helper for callers that haven't
// already consumed stdin; see emitSessionLifecycleFromInput for callers
// that have.
func emitSessionLifecycle(nbEvent string) {
	in, _ := readStdinForHook()
	emitSessionLifecycleFromInput(in, nbEvent)
}

func emitSessionLifecycleFromInput(in event.HookInput, nbEvent string) {
	if in.SessionID == "" {
		// No session id → nothing to correlate downstream. The bash
		// hook would emit anyway with empty fields; we suppress to
		// keep the bus signal-rich.
		return
	}
	env, can := baseEnvelope(in, nbEvent, in.AgentKind())
	if in.Message != "" {
		env["message"] = in.Message
	}
	// R6/X1: emit the bare pane_id the hearth pane arbiter keys on so
	// turn_end/started become a HookReported pane-binding edge — the
	// strongest arbiter hint (design §2.2). Deliberately NOT context_pct
	// (R6: obsoleted by hearth's server-side token computation).
	//
	if pane := sessionLifecyclePaneID(in); pane != "" {
		env["pane_id"] = pane
	}
	publishNbusEnvelope(chanAgentSession, env, can)
}

// sessionLifecyclePaneID returns the pane_id to bind on a lifecycle envelope,
// or "" to omit it.
//
// Subagent-inheritance guard: a Task-tool subagent hook fires with
// ParentToolUseID set (AgentKind() == "host_subagent") but inherits the
// PARENT's TMUX_PANE/ZELLIJ_PANE_ID env. Emitting pane_id for it would bind
// the subagent's session_id to the parent's pane and corrupt hearth's
// one-pane-one-session invariant, so we suppress it and bind only for a
// top-level session. (transcript_path already rides baseEnvelope for both.)
func sessionLifecyclePaneID(in event.HookInput) string {
	if in.IsSubagent() {
		return ""
	}
	return paneIDForArbiter()
}

// paneIDForArbiter returns the bare pane identifier the hearth pane arbiter
// keys on: raw tmux "%N" (hearth stores tmux panes unprefixed, as
// discover_agent_panes emits them), or the qualified "zellij:<session>:<pane>"
// form. Empty when neither multiplexer is present. This differs from
// event.PaneIDQualified only in that tmux is left unprefixed (no "tmux:").
func paneIDForArbiter() string {
	if s, p := os.Getenv("ZELLIJ_SESSION_NAME"), os.Getenv("ZELLIJ_PANE_ID"); s != "" && p != "" {
		return "zellij:" + s + ":" + p
	}
	if p := os.Getenv("TMUX_PANE"); p != "" {
		return p
	}
	// Orca terminals are addressable panes too (hearth sends/captures via the
	// orca CLI); the qualified form is the only form, there is no bare one.
	if h := event.OrcaTerminalHandle(); h != "" {
		return "orca:" + h
	}
	return ""
}

// steeringTargetID returns the id this hook invocation should poll/steer
// against, and a bool that is true when the id is a self-identified subagent.
//
// Claude Code writes a per-agent JSONL transcript. A Task-tool subagent's
// transcript lives at
//
//	.../subagents/agent-<hex>.jsonl
//	.../subagents/workflows/wf_<id>/agent-<hex>.jsonl
//
// where <hex> is the subagent's stable agentId (it equals the `agentId`
// field inside the transcript and is distinct per subagent, while the
// shared session_id is the PARENT's). The top-level (parent) transcript is
// .../<session-uuid>.jsonl and does NOT live under /subagents/.
//
// When the transcript path self-identifies a subagent we return the bare
// hex (no "agent-" prefix, no ".jsonl") so a steer POSTed to
// /sessions/<hex>/commands reaches exactly that subagent. Otherwise we
// return the session_id unchanged — today's behavior.
//
// Fail-safe: any path that does not match the subagent shape, or whose hex
// is empty, falls through to (sessionID, false). The detection is a cheap
// string check and never errors.
func steeringTargetID(transcriptPath, sessionID string) (string, bool) {
	if transcriptPath == "" || !strings.Contains(transcriptPath, "/subagents/") {
		return sessionID, false
	}
	base := filepath.Base(transcriptPath)
	if !strings.HasPrefix(base, "agent-") {
		return sessionID, false
	}
	hex := strings.TrimSuffix(strings.TrimPrefix(base, "agent-"), ".jsonl")
	if hex == "" {
		return sessionID, false
	}
	return hex, true
}

// steeringCursorPath returns the path to the cursor file for the given session.
// The cursor stores the last-seen UnixNano timestamp so each poll only receives
// commands created after the previous poll. Stored under ~/.hearth-loom/steering-cursor/.
//
// The id may be a session uuid OR a subagent hex (see steeringTargetID). Both
// are slash-free single path segments, so the join stays inside the cursor dir.
func steeringCursorPath(sessionID string) string {
	home := os.Getenv("HOME")
	return filepath.Join(home, ".hearth-loom", "steering-cursor", sessionID)
}

// readSteeringCursor reads the last-seen Unix-nano timestamp for a session.
// Returns 0 on any read/parse error (first poll returns everything).
func readSteeringCursor(sessionID string) int64 {
	data, err := os.ReadFile(steeringCursorPath(sessionID))
	if err != nil {
		return 0
	}
	var nano int64
	if err := json.Unmarshal(data, &nano); err != nil {
		return 0
	}
	return nano
}

// writeSteeringCursor persists the last-seen Unix-nano timestamp. Best-effort.
func writeSteeringCursor(sessionID string, nano int64) {
	path := steeringCursorPath(sessionID)
	_ = os.MkdirAll(filepath.Dir(path), 0755)
	data, _ := json.Marshal(nano)
	_ = os.WriteFile(path, data, 0644)
}

// steeringCommandText extracts a human-readable string from a SteeringCommand
// (deserialized as map[string]any from the GET response JSON).
//
// Priority:
//  1. command — top-level shorthand field (e.g. -d '{"command":"..."}')
//  2. payload.text — structured payload, text key
//  3. payload.message — structured payload, message key
//  4. type — fall-back label when nothing else is set
func steeringCommandText(cmd map[string]any) string {
	// 1. Top-level command shorthand.
	if c, ok := cmd["command"].(string); ok && c != "" {
		return c
	}
	// 2-3. Structured payload.
	if payload, ok := cmd["payload"].(map[string]any); ok {
		if text, ok := payload["text"].(string); ok && text != "" {
			return text
		}
		if msg, ok := payload["message"].(string); ok && msg != "" {
			return msg
		}
	}
	// 4. Type as last-resort label.
	if t, ok := cmd["type"].(string); ok && t != "" {
		return "[type:" + t + "]"
	}
	return "[steering command]"
}

// cmdSteeringPoll polls the daemon for pending steering commands addressed to
// this session and outputs a systemMessage so Claude Code injects them as a
// turn message. Uses a per-session cursor file to avoid re-surfacing commands
// seen in previous turns.
//
// Output (when commands are present):
//
//	{"systemMessage": "⚡ Steering: <text>\n<text2>"}
//
// Best-effort: daemon down or 404 → silent. Leave headroom inside the host's
// 1s hook budget for startup, scheduling and output. The shared HTTP client's
// 1.5s timeout exceeds that entire outer budget.
const steeringPollTimeout = 500 * time.Millisecond

func cmdSteeringPoll() {
	in, _ := readStdinForHook()
	if in.SessionID == "" {
		return
	}
	// Self-identify a subagent from its transcript path so steers can be
	// addressed to the individual subagent rather than the shared parent
	// session. Falls back to session_id on any non-match (fail-safe).
	targetID, isSubagent := steeringTargetID(in.TranscriptPath, in.SessionID)
	since := readSteeringCursor(targetID)
	pollURL := fmt.Sprintf("%s/api/v2/sessions/%s/commands?since=%d",
		hearthLoomURL(), targetID, since)
	ctx, cancel := context.WithTimeout(context.Background(), steeringPollTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "claude-hook-fast/steering-poll")
	resp, err := client.Shared.Do(req)
	if err != nil {
		// Daemon down → silent. Hooks must not block.
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return // Never acknowledge commands from a timed-out partial body.
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusServiceUnavailable {
		// Endpoint not yet live or store not wired — silent to keep the hook lean.
		return
	}
	if resp.StatusCode >= 300 {
		hooklog.Writef("steering-poll: status=%d id=%s", resp.StatusCode, targetID)
		return
	}
	if len(body) == 0 || string(body) == "[]" || string(body) == "[]\n" {
		return
	}

	// Parse the response array of SteeringCommands.
	var commands []map[string]any
	if err := json.Unmarshal(body, &commands); err != nil {
		hooklog.Writef("steering-poll: parse error id=%s: %v", targetID, err)
		return
	}
	if len(commands) == 0 {
		return
	}

	// Advance cursor to the latest CreatedAt so these commands aren't re-surfaced.
	var maxNano int64
	for _, cmd := range commands {
		if ts, ok := cmd["created_at"].(string); ok && ts != "" {
			if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				if n := t.UnixNano(); n > maxNano {
					maxNano = n
				}
			}
		}
	}
	if maxNano > since {
		writeSteeringCursor(targetID, maxNano)
	}

	// Format message lines.
	var lines []string
	for _, cmd := range commands {
		lines = append(lines, steeringCommandText(cmd))
	}
	msg := strings.Join(lines, "\n")
	idKind := "session"
	if isSubagent {
		idKind = "subagent"
	}
	hooklog.Writef("steering-poll: injecting %d command(s) %s=%s", len(lines), idKind, targetID)

	out := map[string]any{
		"systemMessage": "⚡ Steering: " + msg,
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
}

// cmdLoomieCheckCompletions is called from the Stop hook. It reads
// ~/.hearth-loom/completions/*.json, surfaces any that belong to the
// current active session as a systemMessage (shown in the Claude Code
// UI), calls notify-send for desktop alert, and moves the files to
// completions/processed/ so they aren't reported twice.
func cmdLoomieCheckCompletions() {
	home := os.Getenv("HOME")
	completionsDir := filepath.Join(home, ".hearth-loom", "completions")
	processedDir := filepath.Join(completionsDir, "processed")
	_ = os.MkdirAll(processedDir, 0755)

	// Read the active session ID written by cmdNbusSessionStart.
	sessionIDBytes, err := os.ReadFile(filepath.Join(home, ".hearth-loom", "active-session-id"))
	if err != nil || len(strings.TrimSpace(string(sessionIDBytes))) == 0 {
		return
	}
	activeSession := strings.TrimSpace(string(sessionIDBytes))

	entries, err := os.ReadDir(completionsDir)
	if err != nil {
		return
	}

	var messages []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(completionsDir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(data, &payload); err != nil {
			continue
		}
		spawnedBy, _ := payload["spawned_by_session"].(string)
		if spawnedBy != activeSession {
			continue
		}

		slug, _ := payload["slug"].(string)
		execID, _ := payload["execution_id"].(string)
		status, _ := payload["status"].(string)
		prURL, _ := payload["pr_url"].(string)

		name := slug
		if name == "" && len(execID) >= 8 {
			name = execID[:8]
		} else if name == "" {
			name = execID
		}

		line := fmt.Sprintf("loomie %s: %s", name, status)
		if prURL != "" {
			line += " — " + prURL
		}
		messages = append(messages, line)
		hooklog.Writef("loomie-check-completions: %s", line)

		// Desktop notification — best-effort, non-blocking.
		go func(msg string) {
			//nolint:gosec // notify-send args are not user-controlled
			_ = runQuiet("notify-send", "-t", "8000", "hearth-loom", msg)
		}(line)

		// Archive the file so it won't be reported again.
		_ = os.Rename(path, filepath.Join(processedDir, e.Name()))
	}

	if len(messages) == 0 {
		return
	}

	// Output systemMessage so Claude Code surfaces it in the UI after the turn.
	out := map[string]any{
		"systemMessage": "🤖 loomie completions:\n" + strings.Join(messages, "\n"),
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
}

// runQuiet runs a command discarding stdout/stderr. Returns error if
// the binary doesn't exist or exits non-zero — callers should ignore.
func runQuiet(name string, args ...string) error {
	cmd := execCmd(name, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

const (
	chanPermissionRequested      = "bus.hearth.session.permission.requested.v1"
	chanSessionQuestion          = "bus.hearth.session.question.v1"
	chanSessionQuestionResponded = "bus.hearth.session.question.responded.v1"
	chanSessionMessage           = "bus.hearth.session.message.v1"
	chanSessionError             = "bus.hearth.session.error.v1"
	chanSessionEnd               = "bus.hearth.session.end.v1"
	chanSubagentLifecycle        = "bus.hearth.subagent.lifecycle.v1"
)

// stampOrcaIdentity adds the Orca managed_by/terminal/worktree/tab fields to
// env when the hook runs inside an Orca-managed PTY.
func stampOrcaIdentity(env map[string]any) {
	if h := event.OrcaTerminalHandle(); h != "" {
		env["managed_by"] = "orca"
		env["orca_terminal"] = h
		env["orca_worktree_id"] = os.Getenv("ORCA_WORKTREE_ID")
		env["orca_tab_id"] = os.Getenv("ORCA_TAB_ID")
	} else if os.Getenv("ORCA_HISTFILE") != "" {
		env["managed_by"] = "orca"
	}
}

// cmdNbusPermissionRequest handles the PermissionRequest hook — fires when
// Claude Code is about to show a permission prompt to the user. Publishes to
// bus.hearth.session.permission.requested.v1 so the phone/watch shows an
// Approve/Deny card instantly, without polling tmux pane captures.
//
// The hook returns nothing (exit 0), so Claude Code still shows the terminal
// prompt — the user can respond there OR via the watch card. Both paths send
// a keystroke back to the pane through the existing reactor/approve flow.
func cmdNbusPermissionRequest() {
	in, _ := readStdinForHook()
	if in.SessionID == "" {
		return
	}
	can, wt := project.Resolve(in.EffectiveCWD())
	paneID := event.PaneIDQualified()
	corrID := uuid.New().String()

	now := time.Now().UTC()
	projShort := filepath.Base(can)

	// AskUserQuestion carries a real question + answer options from the model.
	// Publish to the dedicated question channel instead of the generic permission
	// card, so phone/watch can render the real choices.
	//
	// This handler is called from BOTH PreToolUse (AskUserQuestion matcher) and
	// PermissionRequest (catch-all). PreToolUse always fires first and provides
	// tool_use_id. PermissionRequest fires afterward with no tool_use_id. To avoid
	// triple notifications, skip the PermissionRequest path when tool_use_id is set
	// (PreToolUse already published).
	if in.ToolName == "AskUserQuestion" {
		// Dedup: if we have no tool_use_id, we're the PermissionRequest invocation —
		// PreToolUse already handled this. Skip.
		if in.ToolUseID == "" {
			hooklog.Writef("nbus-permission-request: AskUserQuestion skip (PermissionRequest dup; PreToolUse already published) session=%s", in.SessionID)
			return
		}

		type parsedQ struct {
			text    string
			options []string
		}
		var allQuestions []parsedQ
		var verbatimQuestions []any

		if len(in.ToolInput) > 0 {
			var m map[string]any
			if err := json.Unmarshal(in.ToolInput, &m); err == nil {
				// Primary shape: {"questions": [{"question": "...", "options": [...]}]}
				if qs, ok := m["questions"].([]any); ok && len(qs) > 0 {
					verbatimQuestions = qs
					for _, qi := range qs {
						q, ok := qi.(map[string]any)
						if !ok {
							continue
						}
						text, _ := q["question"].(string)
						var opts []string
						if rawOpts, ok := q["options"].([]any); ok {
							for _, o := range rawOpts {
								switch v := o.(type) {
								case string:
									opts = append(opts, v)
								case map[string]any:
									if label, ok := v["label"].(string); ok && label != "" {
										opts = append(opts, label)
									}
								}
							}
						}
						if text != "" {
							allQuestions = append(allQuestions, parsedQ{text: text, options: opts})
						}
					}
				}
				// Fallback: top-level "question" field
				if len(allQuestions) == 0 {
					if text, _ := m["question"].(string); text != "" {
						allQuestions = append(allQuestions, parsedQ{text: text})
					}
				}
			}
		}
		if len(allQuestions) == 0 {
			allQuestions = append(allQuestions, parsedQ{text: "AskUserQuestion"})
		}

		// Correlate via tool_use_id so PostToolUse can resolve the exact card.
		qCorr := in.ToolUseID

		// Build the questions_all array for multi-phase survey support.
		// Android renders a SurveyCard when questions_all has >1 entry, so all
		// phases are visible upfront instead of being lost when Q1 is answered.
		questionsAll := make([]map[string]any, 0, len(allQuestions))
		for _, q := range allQuestions {
			questionsAll = append(questionsAll, map[string]any{
				"question": q.text,
				"options":  q.options,
			})
		}

		// Full-fidelity: the tool input's questions verbatim (header,
		// multiSelect, option descriptions) for the closed-loop answer driver.
		var questionsOut any = questionsAll
		if verbatimQuestions != nil {
			questionsOut = verbatimQuestions
		}
		env := map[string]any{
			"correlation_id": qCorr,
			"session_id":     in.SessionID,
			"tool_use_id":    in.ToolUseID,
			"question":       allQuestions[0].text,
			"options":        allQuestions[0].options,
			"questions_all":  questionsOut,
			"project":        can,
			"project_short":  projShort,
			"ts":             now.Format(time.RFC3339Nano),
			"pane_id":        paneID,
		}
		stampOrcaIdentity(env)
		publishNbusEnvelope(chanSessionQuestion, env, can)
		hooklog.Writef("nbus-permission-request: published QUESTION corr=%s session=%s pane=%s phases=%d",
			qCorr, in.SessionID, paneID, len(allQuestions))
		return
	}

	// All other tools: publish the generic permission/approval card.
	// Extract exactly what the tool is doing so the watch shows a useful card,
	// not just "Claude Code wants permission". Each tool type has its own field.
	toolSummary, promptText := extractToolAction(in.ToolName, in.ToolInput)

	expires := now.Add(5 * time.Minute)

	env := map[string]any{
		"correlation_id": corrID,
		"session_id":     in.SessionID,
		"pane_id":        paneID,
		"project":        can,
		"project_short":  projShort,
		"worktree":       wt,
		"tool_name":      in.ToolName,
		"tool_summary":   toolSummary,
		"prompt_text":    promptText,
		// Schema bus.hearth.session.permission.requested.v1 requires options as
		// structured objects {label, is_default, checked} — emitting bare strings
		// makes redis-mirror dead-letter the event ("'No' is not of type 'object'")
		// so it never reaches hearth-api and no card is ever shown.
		"options": []map[string]any{
			{"label": "Yes", "is_default": true, "checked": false},
			{"label": "Yes, and don't ask again for this session", "is_default": false, "checked": false},
			{"label": "No", "is_default": false, "checked": false},
		},
		"deep_link":  "session://" + in.SessionID,
		"ts":         now.Format(time.RFC3339Nano),
		"expires_at": expires.Format(time.RFC3339Nano),
		// Rich-card fields (hearth issue #121). prompt_text is schema-capped
		// at 600 chars; these carry the whole request so the phone can show
		// the FULL command, the agent's stated intent, and who is asking.
		"agent_kind":         in.AgentKind(),
		"parent_tool_use_id": in.ParentToolUseID,
		"cwd":                in.EffectiveCWD(),
	}
	stampOrcaIdentity(env)
	for k, v := range permissionRichFields(in.ToolName, in.ToolInput) {
		env[k] = v
	}
	publishNbusEnvelope(chanPermissionRequested, env, can)
	hooklog.Writef("nbus-permission-request: published corr=%s session=%s tool=%s pane=%s",
		corrID, in.SessionID, in.ToolName, paneID)
}

// cmdNbusMessageDisplay handles MessageDisplay (is_partial=false) — the
// authoritative real-time source for session last output. Replaces JSONL
// polling for last_output on phone/watch.
func cmdNbusMessageDisplay() {
	in, raw := readStdinForHook()
	// Temporary (2026-08-05): real MessageDisplay events parse to
	// msg_chars=0, so the payload schema differs from our struct tags.
	// Capture the raw head until the true field names are confirmed.
	traceNote("raw_head", truncate(string(raw), 300))
	// Evidence trail for the message-drop investigation (2026-08-05): record
	// every message the client delivers to the hook layer, including the
	// ones we skip, so a vanished assistant message can be located — traced
	// here means the client had it at display time; absent means it was
	// dropped before any hook ran.
	traceNote("session", in.SessionID)
	traceNote("is_partial", in.IsPartial)
	traceNote("msg_chars", len(in.MessageText))
	traceNote("msg_preview", truncate(in.MessageText, 200))
	if in.SessionID == "" || in.IsPartial || in.MessageText == "" {
		return
	}
	can, wt := project.Resolve(in.EffectiveCWD())
	env, _ := baseEnvelope(in, "message_display", in.AgentKind())
	env["message_text"] = truncate(in.MessageText, 2000)
	env["project"] = can
	env["worktree"] = wt
	publishNbusEnvelope(chanSessionMessage, env, can)
}

// cmdNbusStopFailure handles StopFailure — API error at turn end.
//
// Claude Code supplies StopFailure context in a top-level `error` string. Its
// sampled payloads do not carry a typed cause, so preserve `unknown` rather
// than deriving one from the message or session labels.
func cmdNbusStopFailure() {
	in, raw := readStdinForHook()
	traceNote("raw_head", truncate(string(raw), 600))
	traceNote("parsed_error", in.Error)
	traceNote("parsed_error_type", in.ErrorType)
	traceNote("parsed_error_message", in.ErrorMessage)
	if in.SessionID == "" {
		return
	}
	can, _ := project.Resolve(in.EffectiveCWD())
	env, _ := baseEnvelope(in, "stop_failure", in.AgentKind())
	errorType, errorMessage := stopFailureFields(in)
	env["error_type"] = errorType
	env["error_message"] = errorMessage
	publishNbusEnvelope(chanSessionError, env, can)
}

// stopFailureFields maps the observed payload without inferring a typed cause.
// `error_message` is retained as a legacy fallback for old wrapper payloads.
func stopFailureFields(in event.HookInput) (errorType, errorMessage string) {
	errorType = in.ErrorType
	if errorType == "" {
		errorType = "unknown"
	}
	errorMessage = in.Error
	if errorMessage == "" {
		errorMessage = in.ErrorMessage
	}
	return errorType, errorMessage
}

// cmdNbusSessionEnd handles SessionEnd — session terminated (vs Stop = turn end).
func cmdNbusSessionEnd() {
	in, _ := readStdinForHook()
	if in.SessionID == "" {
		return
	}
	can, _ := project.Resolve(in.EffectiveCWD())
	env, _ := baseEnvelope(in, "session_end", in.AgentKind())
	env["end_reason"] = in.EndReason
	env["turn_count"] = in.TurnCount
	publishNbusEnvelope(chanSessionEnd, env, can)

	// Registry hygiene (see cmd_session_registry.go). Skipped for
	// reason=="clear": the process continues running under a freshly
	// rotated session_id, so its registry file isn't actually ending —
	// CC (or session-init's stale-sessionId repair, for older CC builds)
	// handles that rewrite on the next SessionStart instead.
	if in.EndReason == "clear" {
		return
	}
	srTombstoneEndedSession(srSessionsDir(), in.SessionID, in.EndReason, os.Getpid(), time.Now())
	srResetPaneTitle()
}

// cmdNbusSubagentLifecycle handles SubagentStart and SubagentStop.
// The lifecycle event (started|stopped) is the first CLI argument.
func cmdNbusSubagentLifecycle() {
	lifecycle := "started"
	if flag.NArg() >= 2 {
		lifecycle = flag.Arg(1)
	}
	in, _ := readStdinForHook()
	if in.SessionID == "" {
		return
	}
	can, _ := project.Resolve(in.EffectiveCWD())
	env, _ := baseEnvelope(in, "subagent_"+lifecycle, in.AgentKind())
	env["subagent_type"] = in.SubagentType
	env["subagent_id"] = in.SubagentID
	publishNbusEnvelope(chanSubagentLifecycle, env, can)
}

// extractToolAction returns (summary, fullDetail) for a permission prompt.
// summary is a short actionable label for the notification title/watch chip.
// fullDetail is the full command/path shown in the notification body and watch card.
// permissionRichFieldsMax bounds the untruncated payload fields. Redis stream
// entries and the hearth notifications row both hold this comfortably; a
// heredoc-heavy Bash call is a few KB, a Write of a whole file can be more.
const permissionRichFieldsMax = 16 * 1024

// permissionRichFields returns the full-fidelity companions to
// extractToolAction's truncated summary/detail: `command_full` (the whole
// Bash command / file path / URL — whatever the tool acts on),
// `description` (the model's own one-line intent, which Claude Code attaches
// to Bash calls and which hearth renders as "Intent:"), and `tool_input`
// (the raw input object) — each only when non-empty and within the cap.
func permissionRichFields(toolName string, rawInput json.RawMessage) map[string]any {
	out := map[string]any{}
	if len(rawInput) == 0 {
		return out
	}
	var m map[string]any
	if err := json.Unmarshal(rawInput, &m); err != nil {
		return out
	}
	str := func(key string) string {
		v, _ := m[key].(string)
		return v
	}
	var full string
	switch toolName {
	case "Bash":
		full = str("command")
	case "Edit", "MultiEdit", "Write", "Read", "NotebookEdit":
		full = str("file_path")
		if full == "" {
			full = str("path")
		}
	case "WebFetch", "WebSearch":
		full = str("url")
		if full == "" {
			full = str("query")
		}
	default:
		if c := str("command"); c != "" {
			full = c
		}
	}
	if full != "" {
		if len(full) > permissionRichFieldsMax {
			full = full[:permissionRichFieldsMax]
			out["command_full_truncated"] = true
		}
		out["command_full"] = full
	}
	if d := strings.TrimSpace(str("description")); d != "" {
		out["description"] = truncate(d, 300)
	}
	if len(rawInput) <= permissionRichFieldsMax {
		out["tool_input"] = json.RawMessage(rawInput)
	} else {
		out["tool_input_truncated"] = true
	}
	return out
}

func extractToolAction(toolName string, rawInput json.RawMessage) (summary, detail string) {
	if len(rawInput) == 0 {
		return toolName, toolName
	}
	var m map[string]any
	if err := json.Unmarshal(rawInput, &m); err != nil {
		return toolName, toolName
	}

	str := func(key string) string {
		v, _ := m[key].(string)
		return v
	}

	switch toolName {
	case "Bash":
		cmd := str("command")
		if cmd == "" {
			return "Bash", "Bash"
		}
		// First line of command as summary; full command as detail.
		firstLine := cmd
		if nl := strings.IndexByte(cmd, '\n'); nl > 0 {
			firstLine = cmd[:nl]
		}
		summary = "Bash: " + truncate(firstLine, 80)
		detail = truncate(cmd, 560) // schema maxLength=600; truncate to leave room for encoding overhead
		return

	case "Edit", "MultiEdit":
		path := str("file_path")
		if path == "" {
			path = str("path")
		}
		summary = toolName + ": " + filepath.Base(path)
		detail = path
		return

	case "Write":
		path := str("file_path")
		if path == "" {
			path = str("path")
		}
		summary = "Write: " + filepath.Base(path)
		detail = path
		return

	case "Read":
		path := str("file_path")
		if path == "" {
			path = str("path")
		}
		summary = "Read: " + filepath.Base(path)
		detail = path
		return

	case "Glob":
		pattern := str("pattern")
		summary = "Glob: " + truncate(pattern, 80)
		detail = truncate(pattern, 560)
		return

	case "Grep":
		pattern := str("pattern")
		searchPath := str("path")
		if searchPath != "" {
			summary = "Grep: " + truncate(pattern, 60) + " in " + filepath.Base(searchPath)
		} else {
			summary = "Grep: " + truncate(pattern, 80)
		}
		detail = truncate("grep "+pattern+" "+searchPath, 560)
		return

	case "WebFetch":
		url := str("url")
		summary = "WebFetch: " + truncate(url, 80)
		detail = truncate(url, 560)
		return

	case "WebSearch":
		query := str("query")
		summary = "WebSearch: " + truncate(query, 80)
		detail = truncate(query, 560)
		return

	case "AskUserQuestion":
		// The question text is what the user actually needs to answer.
		var question string
		if qs, ok := m["questions"].([]any); ok && len(qs) > 0 {
			if q, ok := qs[0].(map[string]any); ok {
				question, _ = q["question"].(string)
			}
		}
		if question == "" {
			question, _ = m["question"].(string)
		}
		if question == "" {
			return "AskUserQuestion", "AskUserQuestion"
		}
		summary = truncate(question, 80)
		detail = truncate(question, 560)
		return

	case "mcp__":
		// MCP tool — use the full tool name and input as-is.
		fallthrough
	default:
		// Unknown tool: show the full JSON input so the user can make an
		// informed decision instead of seeing "wants permission".
		b, _ := json.Marshal(m)
		detail = truncate(string(b), 400)
		if desc := str("description"); desc != "" {
			summary = toolName + ": " + truncate(desc, 80)
		} else {
			summary = toolName + ": " + truncate(detail, 80)
		}
		return
	}
}

// truncate caps a string at max runes without splitting UTF-8.
func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// Activity summaries are whitelists of metadata: paths, byte lengths, dispatch
// labels, command verbs. File bodies, tool output and dispatch prompts never
// enter them.

// maxActivityVerbs caps how many command verbs a Bash summary lists.
const maxActivityVerbs = 8

func marshalSummary(m map[string]any) string {
	buf, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(buf)
}

// boundToolSummary returns the compact JSON metadata summary for a tool input.
// Empty when no input was supplied.
func boundToolSummary(toolName string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return marshalSummary(map[string]any{"input_bytes": len(raw)})
	}
	str := func(k string) (string, bool) { s, ok := m[k].(string); return s, ok }
	out := map[string]any{}
	putLen := func(dst, src string) {
		if s, ok := str(src); ok {
			out[dst] = len(s)
		}
	}
	putPath := func(keys ...string) {
		for _, k := range keys {
			if s, ok := str(k); ok && s != "" {
				out[k] = s
				return
			}
		}
	}
	switch toolName {
	case "Write":
		putPath("file_path", "path")
		putLen("content_bytes", "content")
	case "Edit":
		putPath("file_path", "path")
		putLen("old_string_bytes", "old_string")
		putLen("new_string_bytes", "new_string")
	case "MultiEdit":
		putPath("file_path", "path")
		if edits, ok := m["edits"].([]any); ok {
			var oldB, newB int
			for _, e := range edits {
				if em, ok := e.(map[string]any); ok {
					if s, ok := em["old_string"].(string); ok {
						oldB += len(s)
					}
					if s, ok := em["new_string"].(string); ok {
						newB += len(s)
					}
				}
			}
			out["edits"] = len(edits)
			out["old_string_bytes"] = oldB
			out["new_string_bytes"] = newB
		}
	case "NotebookEdit":
		putPath("notebook_path", "file_path")
		putLen("new_source_bytes", "new_source")
	case "Read":
		putPath("file_path", "path")
		for _, k := range []string{"offset", "limit"} {
			if v, ok := m[k].(float64); ok {
				out[k] = v
			}
		}
	case "Bash":
		if c, ok := str("command"); ok {
			out["command"] = bashVerbs(c)
			out["command_bytes"] = len(c)
			if class, phrase := classifyVerify(c); class != "" {
				out["verify_class"] = class
				out["verify_cmd"] = phrase
			}
			if ops := bashGitOps(c); ops != "" {
				out["git_ops"] = ops
			}
		}
	case "Skill":
		if s, ok := str("skill"); ok && skillNameChars.MatchString(s) {
			out["skill"] = s
		}
		putLen("args_bytes", "args")
	case "Agent", "Task", "Workflow":
		for _, k := range []string{"description", "subagent_type", "model", "name"} {
			if s, ok := str(k); ok {
				out[k] = truncate(s, 300)
			}
		}
		if v, ok := m["run_in_background"].(bool); ok {
			out["run_in_background"] = v
		}
		putLen("prompt_bytes", "prompt")
		putLen("script_bytes", "script")
	case "Glob":
		if s, ok := str("pattern"); ok {
			out["pattern"] = truncate(s, 200)
		}
		putPath("path")
	case "Grep":
		putPath("path")
		putLen("pattern_bytes", "pattern")
	case "WebFetch":
		if s, ok := str("url"); ok {
			out["url"] = stripURLSecrets(s)
		}
	case "WebSearch":
		putLen("query_bytes", "query")
	default:
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out["input_keys"] = keys
		out["input_bytes"] = len(raw)
	}
	return marshalSummary(out)
}

// bashVerbs reduces a shell command to the executable names of its segments.
// Env assignments, arguments, flags and heredoc bodies are dropped, so a
// credential passed inline never reaches the bus.
func bashVerbs(cmd string) string {
	var verbs []string
	seen := map[string]bool{}
	for _, seg := range splitShell(cmd) {
		v, _ := leadingVerb(seg)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		verbs = append(verbs, v)
		if len(verbs) == maxActivityVerbs {
			break
		}
	}
	return strings.Join(verbs, " ")
}

// stripURLSecrets keeps scheme, host and path; userinfo, query and fragment go.
func stripURLSecrets(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Hostname() + u.Path
}

// skillNameChars admits skill ids ("beads", "code-review:code-review",
// "apps/web:deploy"); anything else is dropped rather than emitted.
var skillNameChars = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,79}$`)

// activityResponseSummary is tool_response_summary for an activity event: the
// failure summary for PostToolUseFailure, else size and error flag, plus the
// verify outcome, interrupt and background-launch flags for Bash.
func activityResponseSummary(in event.HookInput) string {
	if isToolFailure(in) {
		return failureResponseSummary(in)
	}
	s := boundedToolResponseSummary(in.ToolResponse)
	if in.ToolName != "Bash" || s == "" {
		return s
	}
	outcome, interrupted, background := bashVerifyOutcome(claimGateBashCommand(in.ToolInput), in.ToolResponse)
	if outcome == "" && !interrupted && !background {
		return s
	}
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) != nil {
		return s
	}
	if outcome != "" {
		m["verify_outcome"] = outcome
	}
	if interrupted {
		m["interrupted"] = true
	}
	if background {
		m["background"] = true
	}
	return marshalSummary(m)
}

// boundedToolResponseSummary reports only the size and error flag of a tool
// response. Empty for nil, empty, JSON null, empty object or empty array —
// callers rely on the empty string to omit the field.
func boundedToolResponseSummary(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "{}", "[]":
		return ""
	}
	isErr := false
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		isErr, _ = m["is_error"].(bool)
	}
	return marshalSummary(map[string]any{"bytes": len(raw), "is_error": isErr})
}
