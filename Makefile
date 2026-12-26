# claude-hook-fast — build/test/install the hook binaries invoked by every
# live Claude Code and Codex session.
#
# `make install` is live-safe: it gates on `go test`, builds each binary to a
# temp name in $(BIN), backs up the currently-running binary, then renames the
# new one over it. A rename survives a running executable; a plain `cp` over it
# would risk ETXTBSY (text file busy) while a session is mid-hook. Temp and
# destination share $(BIN) so the rename is atomic (same filesystem).
#
# Override the destination with `make install BIN=/somewhere/bin`.

BIN ?= $(HOME)/.local/bin
GO  ?= go
TS  := $(shell date +%Y%m%d-%H%M%S)

.PHONY: build test install install-claude-hook-fast install-codex-hook \
        install-codex-host-policy check-codex-host-policy \
        install-hearth-loom-hook install-agy-hook install-steward clean-baks \
        install-buildtrace uninstall-buildtrace install-playwright-gate test-playwright-gate

build:
	$(GO) build ./...

test:
	$(GO) test ./...

# Each install leaves a dated copy to go back to. The last five stay; copies with a name of their own are not touched.
keep-five = @ls -t "$(BIN)/$(1)".bak-20[0-9][0-9]* 2>/dev/null | tail -n +6 | xargs -r -d '\n' rm -f --

# Default install = the two binaries actually deployed to $(BIN):
# claude-hook-fast (CC hooks) and codex-hook (Codex hooks). Gated on tests so a
# broken tree never reaches every live session. hearth-loom-hook is opt-in
# (install-hearth-loom-hook) — it is not deployed to $(BIN) today.
install: test install-claude-hook-fast install-codex-hook
	@echo "installed: claude-hook-fast, codex-hook -> $(BIN)"

# --- per-binary atomic installs (main package -> installed name) ---

install-claude-hook-fast:
	@mkdir -p "$(BIN)"
	$(GO) build -o "$(BIN)/.claude-hook-fast.new" ./tools/claude-hooks
	@[ -f "$(BIN)/claude-hook-fast" ] && cp -p "$(BIN)/claude-hook-fast" "$(BIN)/claude-hook-fast.bak-$(TS)" || true
	mv -f "$(BIN)/.claude-hook-fast.new" "$(BIN)/claude-hook-fast"
	$(call keep-five,claude-hook-fast)
	@echo "  claude-hook-fast -> $(BIN)/claude-hook-fast"

install-codex-hook:
	@mkdir -p "$(BIN)"
	$(GO) build -o "$(BIN)/.codex-hook.new" ./cmd/codex-hook
	@[ -f "$(BIN)/codex-hook" ] && cp -p "$(BIN)/codex-hook" "$(BIN)/codex-hook.bak-$(TS)" || true
	mv -f "$(BIN)/.codex-hook.new" "$(BIN)/codex-hook"
	$(call keep-five,codex-hook)
	@echo "  codex-hook -> $(BIN)/codex-hook"

install-codex-host-policy: test install-codex-hook
	$(GO) run ./cmd/codex-host-policy install --hook "$(BIN)/codex-hook"
	codex --strict-config --version

check-codex-host-policy:
	$(GO) run ./cmd/codex-host-policy check --hook "$(BIN)/codex-hook"
	codex --strict-config --version

install-hearth-loom-hook:
	@mkdir -p "$(BIN)"
	$(GO) build -o "$(BIN)/.hearth-loom-hook.new" ./cmd/hearth-loom-hook
	@[ -f "$(BIN)/hearth-loom-hook" ] && cp -p "$(BIN)/hearth-loom-hook" "$(BIN)/hearth-loom-hook.bak-$(TS)" || true
	mv -f "$(BIN)/.hearth-loom-hook.new" "$(BIN)/hearth-loom-hook"
	$(call keep-five,hearth-loom-hook)
	@echo "  hearth-loom-hook -> $(BIN)/hearth-loom-hook"

# Installs to agy-hook-go (NOT agy-hook — the live binary at
# ~/.local/bin/agy-hook is still the Python prototype until
# ~/.gemini/config/hooks.json is switched over after review).
install-agy-hook:
	@mkdir -p "$(BIN)"
	$(GO) build -o "$(BIN)/.agy-hook-go.new" ./cmd/agy-hook
	@[ -f "$(BIN)/agy-hook-go" ] && cp -p "$(BIN)/agy-hook-go" "$(BIN)/agy-hook-go.bak-$(TS)" || true
	mv -f "$(BIN)/.agy-hook-go.new" "$(BIN)/agy-hook-go"
	$(call keep-five,agy-hook-go)
	@echo "  agy-hook-go -> $(BIN)/agy-hook-go"

# buildtrace: one static binary, installed once as `buildtrace` and once per shim
# name. Shims are copies, not symlinks: an installer that later writes a real
# tool to the same path replaces our copy instead of writing through a symlink
# into the binary. A path is only replaced when it is missing or already ours
# (it carries the shim marker). BUILDTRACE_SHIMS overrides the name list.
BUILDTRACE_SHIMS ?= go make npm pytest python3 python blender

install-buildtrace:
	$(GO) test ./internal/buildtrace
	@mkdir -p "$(BIN)"
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags='-s -w' -o "$(BIN)/.buildtrace.new" ./cmd/buildtrace
	@set -e; for n in buildtrace $(BUILDTRACE_SHIMS); do \
	  dst="$(BIN)/$$n"; \
	  if [ -e "$$dst" ] && ! grep -aq buildtrace-shim-marker-v1 "$$dst"; then \
	    echo "  skip $$n: $$dst is not a buildtrace copy"; continue; fi; \
	  cp -p "$(BIN)/.buildtrace.new" "$(BIN)/.$$n.bt-new" && mv -f "$(BIN)/.$$n.bt-new" "$$dst"; \
	  echo "  $$n -> $$dst"; \
	done
	@rm -f "$(BIN)/.buildtrace.new"

# Removes every shim copy (only files that carry the marker) and the binary.
uninstall-buildtrace:
	@for n in buildtrace $(BUILDTRACE_SHIMS); do \
	  dst="$(BIN)/$$n"; \
	  if [ -f "$$dst" ] && grep -aq buildtrace-shim-marker-v1 "$$dst"; then rm -f "$$dst"; echo "  removed $$dst"; fi; \
	done

# The Playwright copy that the page scripts of every project share. A reinstall of
# the package drops the last line of its index.js, so run this again after one.
PLAYWRIGHT ?= $(HOME)/data2/forge-out/arpg-survivors/_tools/playwright/node_modules/playwright-core

test-playwright-gate:
	node --test tools/playwright-gate/gate.test.mjs

install-playwright-gate: test-playwright-gate
	cp tools/playwright-gate/gate.cjs "$(PLAYWRIGHT)/gate.cjs"
	@grep -q gate.cjs "$(PLAYWRIGHT)/index.js" || printf '%s\n' 'try { module.exports = require("./gate.cjs")(module.exports); } catch {}' >> "$(PLAYWRIGHT)/index.js"
	@tail -n 1 "$(PLAYWRIGHT)/index.js"

install-steward: test
	@mkdir -p "$(BIN)"
	$(GO) build -trimpath -ldflags='-s -w' -o "$(BIN)/.claude-steward.new" ./cmd/claude-steward
	@[ -f "$(BIN)/claude-steward" ] && cp -p "$(BIN)/claude-steward" "$(BIN)/claude-steward.bak-$(TS)" || true
	mv -f "$(BIN)/.claude-steward.new" "$(BIN)/claude-steward"
	$(call keep-five,claude-steward)
	@echo "  claude-steward -> $(BIN)/claude-steward"

# Housekeeping: prune install backups older than 14 days.
clean-baks:
	@find "$(BIN)" -maxdepth 1 -name '*.bak-*' -mtime +14 -print -delete 2>/dev/null || true
