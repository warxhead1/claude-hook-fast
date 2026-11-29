package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/warxhead1/claude-hook-fast/internal/hooks/hooklog"
	"github.com/warxhead1/claude-hook-fast/tools/claude-hooks/internal/hookio"
)

const (
	claudeImplementerWindow    = 2 * time.Hour
	claudeImplementerWarnAt    = 3
	claudeImplementerStateFile = "dispatch-implementers.json"
)

// dispatchGuardNow is overridden in tests to control time deterministically.
var dispatchGuardNow = time.Now

// cmdDispatchModelGuard blocks Agent/Task dispatches that omit `model`, which
// causes the subagent to silently inherit the session model.
// Also catches Workflow scripts where some agent() calls lack model:.
//
// Fail-open: any parse error or unrelated tool → exit 0.
// Block signal: exit 2 + human-readable message on stderr.
func cmdDispatchModelGuard() {
	input, ok := hookio.ReadHookInput()
	if !ok {
		return // fail-open: bad stdin
	}

	switch input.ToolName {
	case "Agent", "Task":
		guardAgentModel(input)
	case "Workflow":
		guardWorkflowModels(input)
	default:
		return // unrelated tool — pass
	}
}

func agentBlockMsg(description string) string {
	return fmt.Sprintf(`DISPATCH BLOCKED — blank model will inherit the session model.

  Description: %q

  A blank or missing model makes the subagent inherit the CURRENT SESSION
  model, the most expensive tier. Set model explicitly, routed by what would
  catch a subtly wrong answer (~/.claude/CLAUDE.md § Model Tiering Discipline):

    model: "haiku"    mechanical, fully specified: apply-these-edits, grep sweeps, verify loops
    model: "sonnet"   testable work: handlers, migrations, adapters, exploration (a gate catches mistakes)
    model: "opus"     craft-heavy implementation from a design that already exists
    (default/Fable)   judgment with no mechanical reviewer: write it in the lead session, do not dispatch it

  Fix: add the tier that fits to the Agent/Task call.`, description)
}

func workflowBlockMsg(agentCount, modelCount int) string {
	return fmt.Sprintf(`WORKFLOW BLOCKED — not all agent() calls have model: specified.

  Found %d agent() call(s) but only %d model: spec(s).
  Agents without model: inherit the session model and burn tokens.

  Fix: add a model tier to every agent() call: 'haiku' (mechanical),
  'sonnet' (testable work), 'opus' (craft from an existing design).
  Example:
    agent("Do the thing", { model: 'sonnet', prompt: "..." })`, agentCount, modelCount)
}

func guardAgentModel(input *hookio.HookInput) {
	if len(input.ToolInput) == 0 {
		return // fail-open
	}
	var ti map[string]any
	if err := json.Unmarshal(input.ToolInput, &ti); err != nil {
		return // fail-open: malformed input
	}

	model := strings.TrimSpace(func() string {
		v, _ := ti["model"].(string)
		return v
	}())

	if model != "" {
		warnClaudeImplementerFanout(input.SessionID, model, ti)
		return // explicit model present — pass
	}

	description, _ := ti["description"].(string)
	fmt.Fprintln(os.Stderr, agentBlockMsg(description))
	hooklog.Writef("dispatch-model-guard: BLOCKED Agent/Task (blank model) description=%q", description)
	hookExit(2)
}

func guardWorkflowModels(input *hookio.HookInput) {
	if len(input.ToolInput) == 0 {
		return // fail-open
	}
	var ti map[string]any
	if err := json.Unmarshal(input.ToolInput, &ti); err != nil {
		return // fail-open
	}

	script, _ := ti["script"].(string)
	if script == "" {
		return // fail-open: no script field
	}

	agentCount := strings.Count(script, "agent(")
	modelCount := strings.Count(script, "model:")

	if agentCount == 0 || modelCount >= agentCount {
		return // fully covered — pass
	}

	fmt.Fprintln(os.Stderr, workflowBlockMsg(agentCount, modelCount))
	hooklog.Writef("dispatch-model-guard: BLOCKED Workflow (agent=%d model=%d)", agentCount, modelCount)
	hookExit(2)
}

func isClaudeImplementer(model, isolation string) bool {
	if strings.TrimSpace(isolation) != "worktree" {
		return false
	}
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(m, "haiku") {
		return false
	}
	return m == "opus" || m == "sonnet" || m == "fable" || strings.HasPrefix(m, "claude-")
}

func dispatchImplementerStatePath() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "claude-hook-fast", claudeImplementerStateFile)
}

func neonFanoutContext(n int) string {
	return fmt.Sprintf(
		"This is Claude implementer lane %d in 2 h. "+
			"Implementation lanes default to Neon via neon-run (orchestrator-profile.md, Prefer Neon lanes). "+
			"Keep Claude for judgment lanes and one review per wave. "+
			"State the per-tier plan in one line before fanning out.",
		n,
	)
}

func neonFanoutOutput(n int) []byte {
	out, err := json.Marshal(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "PreToolUse",
			"additionalContext": neonFanoutContext(n),
		},
	})
	if err != nil {
		return nil
	}
	return out
}

// recordClaudeImplementer records a Claude implementer dispatch for sessionID,
// prunes entries older than claudeImplementerWindow, and returns the updated
// count for sessionID within the window. Fails open on any I/O error; a
// corrupt state file is reset to empty so the hook never blocks and self-heals.
func recordClaudeImplementer(sessionID string, now time.Time) (int, error) {
	statePath := dispatchImplementerStatePath()
	if statePath == "" {
		return 0, fmt.Errorf("no state path")
	}
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}

	lockFile, err := os.OpenFile(statePath+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return 0, err
	}
	defer lockFile.Close()
	// A held lock never stalls a dispatch: retry for up to 200 ms, then skip the count.
	locked := false
	for i := 0; i < 20; i++ {
		if syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			locked = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !locked {
		return 0, fmt.Errorf("state lock busy")
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	state := make(map[string][]int64)
	if raw, err := os.ReadFile(statePath); err == nil {
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &state); err != nil {
				hooklog.Writef("dispatch-model-guard: corrupt state file %s, resetting: %v", statePath, err)
				state = make(map[string][]int64)
			}
		}
	} else if !os.IsNotExist(err) {
		return 0, err
	}

	cutoff := now.Add(-claudeImplementerWindow).Unix()
	for sid, stamps := range state {
		kept := stamps[:0]
		for _, ts := range stamps {
			if ts > cutoff {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(state, sid)
		} else {
			state[sid] = kept
		}
	}

	state[sessionID] = append(state[sessionID], now.Unix())
	count := len(state[sessionID])

	encoded, err := json.Marshal(state)
	if err != nil {
		return 0, err
	}

	tmp, err := os.CreateTemp(dir, "dispatch-implementers-*.tmp")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return 0, err
	}
	if err := os.Rename(tmpName, statePath); err != nil {
		_ = os.Remove(tmpName)
		return 0, err
	}
	return count, nil
}

func warnClaudeImplementerFanout(sessionID, model string, ti map[string]any) {
	iso, _ := ti["isolation"].(string)
	if !isClaudeImplementer(model, iso) || sessionID == "" {
		return
	}
	count, err := recordClaudeImplementer(sessionID, dispatchGuardNow())
	if err != nil {
		hooklog.Writef("dispatch-model-guard: state error (fail-open): %v", err)
		return
	}
	if count < claudeImplementerWarnAt {
		return
	}
	out := neonFanoutOutput(count)
	if len(out) == 0 {
		return
	}
	hooklog.Writef("dispatch-model-guard: WARN claude implementer lane %d in 2h session=%q model=%q", count, sessionID, model)
	fmt.Fprintln(os.Stdout, string(out))
}
