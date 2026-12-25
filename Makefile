# Common Go development commands for AIRA. Run targets from the repository
# root; the hooks also invoke these targets from any cwd.

GO ?= go
GO_BIN := $(shell $(GO) env GOROOT 2>/dev/null)/bin
export PATH := $(GO_BIN):$(HOME)/.local/bin:$(PATH)

.PHONY: fmt fmt-check vet lint build build-aira-bin dist test test-store test-docs race cover fuzz tidy ci ci-steps install-hooks claude-mod-check install-aira install-intel install-intel-service install-ollama-service install install-no-intel

# AIRA-205. The file set every gofmt-driving target shares, defined ONCE. It was
# previously spelled out at three sites, and a nested-worktree exclusion added to
# one would have been missing from the other two -- which is how ./.claude went
# unexcluded here in the first place.
#
# ./.claude holds this harness's own per-agent worktrees: full checkouts owned by
# OTHER concurrently-running sessions. Measured before this exclusion, they were
# 8,681 of the 9,222 files selected -- 94%. Reaching into them is not merely
# wasteful: `fmt` runs gofmt -w and goimports -w, so it REWRITES a neighbour's
# in-progress files, and `fmt-check` runs in the pre-commit hook, so a
# neighbour's mid-edit file could fail the owner's commit.
GO_SRC_FIND := find . -type f -name '*.go' -not -path './vendor/*' -not -path './.worktrees/*' -not -path './.claude/*'

fmt:
	@files="$$($(GO_SRC_FIND))"; \
	if [ -n "$$files" ]; then gofmt -w $$files; fi
	@if command -v goimports >/dev/null 2>&1; then \
		files="$$($(GO_SRC_FIND))"; \
		if [ -n "$$files" ]; then goimports -w $$files; fi; \
	else \
		echo "goimports is not installed; run: go install golang.org/x/tools/cmd/goimports@latest"; \
	fi

fmt-check:
	@files="$$($(GO_SRC_FIND))"; \
	if [ -n "$$files" ] && gofmt -l $$files | grep -q .; then \
		echo "gofmt check failed; run 'make fmt'" >&2; \
		gofmt -l $$files; \
		exit 1; \
	fi

vet:
	$(GO) vet ./...

lint:
	@if ! command -v golangci-lint >/dev/null 2>&1; then \
		echo "lint skipped: golangci-lint unavailable or incompatible with go1.25; install golangci-lint v2"; \
	elif golangci-lint run; then \
		:; \
	else \
		echo "lint skipped: golangci-lint unavailable or incompatible with go1.25; install golangci-lint v2"; \
	fi

build:
	$(GO) build ./...

# Local equivalent of .github/workflows/release.yml's matrix build: both
# static linux/amd64 and linux/arm64 aira binaries, same flags, in dist/.
# Kept separate from `build` above, which stays a fast whole-module compile
# check (a dependency of `ci`/the pre-push gate) and must not slow down or
# start writing release artifacts.
DIST_DIR := dist
DIST_ARCHES := amd64 arm64

dist:
	@mkdir -p $(DIST_DIR)
	@for arch in $(DIST_ARCHES); do \
		out="$(DIST_DIR)/aira-linux-$$arch"; \
		echo "building $$out"; \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch $(GO) build -trimpath -ldflags "-s -w" -o "$$out" ./cmd/aira || exit 1; \
		sha256sum "$$out" > "$$out.sha256"; \
	done
	@file $(DIST_DIR)/aira-linux-*

# The explicit -timeout is load-bearing, not decoration. AIRA-20 widened every test
# liveness backstop so a hang is reported by name instead of by wall clock; a few of
# those firing in one package can approach go test's silent 10m default, which aborts
# the whole binary with a goroutine dump and hides the named failure the backstops
# exist to produce. -race multiplies both the run time and the backstops.
#
# AIRA-357. TEST_TMPDIR runs go test with TMPDIR on a short per-run tmpfs
# directory (/dev/shm/t.XXXX) on a local box, and unchanged under CI (CI set)
# or when /dev/shm is missing or short of space; the store's synchronous(FULL)
# fsyncs dominate these suites on the WSL disk (measured: internal/store
# 656 s -> 124 s, internal/daemon 343 s -> 132 s). The script's header has the
# rules, the fallback threshold and the stale-directory sweep that cleans up
# after a hard-killed run. `AIRA_TEST_TMPFS=0 make test` opts out for one run.
TEST_TMPDIR := bash .githooks/test-tmpdir

test:
	$(TEST_TMPDIR) $(GO) test ./... -count=1 -timeout 20m

# AIRA-315, AIRA-359. The pre-push hook's narrowed targets, each ONE named test
# (pinned by TestMakefileNarrowedPrePushTargets). Neither goes through
# .githooks/ci-pass, so neither records a tree-pass marker: only `make ci` does.
# test-store: a push touching .aira/tickets/ runs the one test that parses the
# repository's own ticket files. test-docs: a push touching docs/ runs the one
# whole-tree text test that reads documents.
test-store:
	$(TEST_TMPDIR) $(GO) test ./internal/store -run '^TestTheRepositorysOwnTicketFilesAreReadable$$' -count=1 -timeout 20m

test-docs:
	$(TEST_TMPDIR) $(GO) test ./internal/daemon -run '^TestNoLiveCodeOrDocNamesTheDeletedPrior$$' -count=1 -timeout 20m

race:
	$(TEST_TMPDIR) $(GO) test ./... -race -count=1 -timeout 40m

cover:
	$(GO) test ./... -coverprofile=coverage.out -timeout 20m
	$(GO) tool cover -func=coverage.out | tail -n 1

fuzz:
	@set -e; \
	for pkg in $$($(GO) list ./...); do \
		for fuzz in $$($(GO) test -list '^Fuzz' "$$pkg" | awk '/^Fuzz/ {print $$1}'); do \
			echo "Fuzzing $$pkg/$$fuzz for 10s"; \
			$(GO) test -run '^$$' -fuzz="$$fuzz" -fuzztime=10s "$$pkg"; \
		done; \
	done

tidy:
	$(GO) mod tidy

# AIRA-284. `claude plugin validate` and `claude plugin test` on the Claude Code
# mod that `aira install --claude-usage-mod` embeds (internal/install/claudemod).
# Both run against a COPY under ~/tmp (the repo tree is never the plugin folder,
# and nothing is installed into ~/.claude). With no `claude` CLI, or one without
# `plugin test`, nothing was checked: the target says UNEVALUATED in capitals and
# exits 0 so a CI box without claude is not red, but it is never reported as a
# pass. A validate or test failure is a real failure (exit non-zero).
CLAUDE_MOD_SRC := internal/install/claudemod

claude-mod-check:
	@if ! command -v claude >/dev/null 2>&1; then \
		echo "claude-mod-check: UNEVALUATED (the claude CLI is not installed; the embedded aira-usage mod was neither validated nor tested)"; \
		exit 0; \
	fi; \
	if ! claude plugin --help 2>&1 | grep -Eq '^ +test( |$$)' || ! claude plugin --help 2>&1 | grep -Eq '^ +validate( |$$)'; then \
		echo "claude-mod-check: UNEVALUATED (this claude has no 'plugin validate' / 'plugin test'; the embedded aira-usage mod was neither validated nor tested)"; \
		exit 0; \
	fi; \
	set -e; \
	mkdir -p "$$HOME/tmp"; \
	stage="$$(mktemp -d "$$HOME/tmp/aira-claude-mod.XXXXXX")"; \
	trap 'rm -rf "$$stage"' EXIT; \
	mkdir -p "$$stage/aira-usage"; \
	cp -R $(CLAUDE_MOD_SRC)/. "$$stage/aira-usage/"; \
	claude plugin validate "$$stage/aira-usage"; \
	(cd "$$stage/aira-usage" && claude plugin test .); \
	echo "claude-mod-check: ok (plugin validate and plugin test passed on a copy of $(CLAUDE_MOD_SRC))"

# AIRA-355. The ci steps run in a sub-make under .githooks/ci-pass, which exits
# with their status and, only when every step passed from a clean worktree
# (same HEAD tree before and after, no flag or variable override), records a
# pass for that tree under the git common dir. The pre-push hook skips its full
# `make ci` when every pushed branch's tree has such a record.
# The steps are a fixed target (not a variable, and run through a literal
# `make`) so no command-line override or MAKE=... of the outer make reaches them.
ci-steps: fmt-check vet build test claude-mod-check

ci:
	@bash .githooks/ci-pass run "$(origin GO)" make --no-print-directory ci-steps

install-hooks:
	git config core.hooksPath .githooks
	chmod +x .githooks/pre-commit .githooks/pre-push .githooks/ci-pass .githooks/test-tmpdir

# Companion Rust binary (`aira-intel`). Kept strictly separate from Go `build`,
# `test`, `dist`, and `ci` so pure-Go targets remain fast and Rust-independent.
CARGO ?= cargo
BINDIR ?= $(HOME)/.local/bin
SYSTEMD_USER_DIR ?= $(HOME)/.config/systemd/user
OLLAMA_BIN ?= $(shell command -v ollama 2>/dev/null || echo /usr/local/bin/ollama)
OLLAMA_HOST ?= 127.0.0.1:18422
OLLAMA_MODELS ?= $(HOME)/models/ollama
AIRA_INSTALL_INTEL ?= 1
AIRA_INSTALL_BOARD_HOOKS ?= 1
AIRA_INSTALL_BOARD_HOOKS_FLAG := $(if $(filter 0,$(AIRA_INSTALL_BOARD_HOOKS)),,--board-hooks)
INTEL_MANIFEST := rust/aira-intel/Cargo.toml
INTEL_DIST_ARCH := $(shell uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')

.PHONY: build-intel test-intel clippy-intel dist-intel

build-aira-bin:
	@mkdir -p bin
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w" -o bin/aira ./cmd/aira

install-aira: build-aira-bin
	@mkdir -p $(BINDIR)
	install -m 0755 bin/aira $(BINDIR)/aira

build-intel:
	$(CARGO) build --release --manifest-path $(INTEL_MANIFEST) --bin aira-intel

install-intel: build-intel
	@mkdir -p $(BINDIR)
	install -m 0755 rust/aira-intel/target/release/aira-intel $(BINDIR)/aira-intel

install-intel-service:
	@mkdir -p $(SYSTEMD_USER_DIR)
	@tmp="$(SYSTEMD_USER_DIR)/.aira-intel.service.tmp.$$$$"; \
	printf '%s\n' \
		'[Unit]' \
		'Description=AIRA code and repository intelligence daemon (aira-intel)' \
		'After=default.target' \
		'' \
		'[Service]' \
		'ExecStart=$(BINDIR)/aira-intel serve' \
		'Environment=PATH=$(BINDIR):$(HOME)/.cargo/bin:$(GO_BIN):/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin' \
		'Nice=10' \
		'IOSchedulingClass=best-effort' \
		'IOSchedulingPriority=6' \
		'CPUWeight=50' \
		'IOWeight=50' \
		'MemoryAccounting=yes' \
		'MemoryMax=2G' \
		'MemoryHigh=1536M' \
		'TasksMax=512' \
		'Restart=always' \
		'RestartSec=2' \
		'' \
		'[Install]' \
		'WantedBy=default.target' \
		> "$$tmp" && mv -f "$$tmp" $(SYSTEMD_USER_DIR)/aira-intel.service
	systemctl --user daemon-reload
	systemctl --user enable --now aira-intel.service
	systemctl --user restart aira-intel.service

# Opt-in isolated local Ollama GPU sidecar with Win10+WSL2 zero-stutter guardrails.
# Strictly opt-in: never invoked by `make ci`, `make test`, `make dist`, or default `./install.sh`.
install-ollama-service:
	@mkdir -p $(SYSTEMD_USER_DIR) $(OLLAMA_MODELS)
	@tmp="$(SYSTEMD_USER_DIR)/.aira-ollama.service.tmp.$$$$"; \
	printf '%s\n' \
		'[Unit]' \
		'Description=AIRA Isolated Ollama GPU Sidecar (Win10/WSL2 GPU-friendly)' \
		'After=default.target' \
		'' \
		'[Service]' \
		'ExecStart=$(OLLAMA_BIN) serve' \
		'Environment="OLLAMA_HOST=$(OLLAMA_HOST)"' \
		'Environment="OLLAMA_MODELS=$(OLLAMA_MODELS)"' \
		'Environment="OLLAMA_NO_CLOUD=1"' \
		'Environment="OLLAMA_LLM_LIBRARY=cuda_v13"' \
		'Environment="OLLAMA_VULKAN=0"' \
		'Environment="OLLAMA_IGPU_ENABLE=0"' \
		'Environment="CUDA_VISIBLE_DEVICES=0"' \
		'Environment="CUDA_DEVICE_ORDER=PCI_BUS_ID"' \
		'Environment="GGML_CUDA_DISABLE_GRAPHS=1"' \
		'Environment="GGML_CUDA_ENABLE_UNIFIED_MEMORY=0"' \
		'Environment="LLAMA_ARG_BATCH=256"' \
		'Environment="LLAMA_ARG_UBATCH=128"' \
		'Environment="LLAMA_ARG_CACHE_RAM=512"' \
		'Environment="OLLAMA_MAX_LOADED_MODELS=1"' \
		'Environment="OLLAMA_NUM_PARALLEL=1"' \
		'Environment="OLLAMA_GPU_OVERHEAD=4294967296"' \
		'Environment="LLAMA_ARG_FIT_TARGET=4096"' \
		'Environment="OLLAMA_CONTEXT_LENGTH=4096"' \
		'Environment="OLLAMA_FLASH_ATTENTION=1"' \
		'Environment="OLLAMA_KV_CACHE_TYPE=q8_0"' \
		'Environment="OLLAMA_KEEP_ALIVE=5m"' \
		'Nice=10' \
		'CPUWeight=50' \
		'IOWeight=50' \
		'Restart=on-failure' \
		'RestartSec=3' \
		'' \
		'[Install]' \
		'WantedBy=default.target' \
		> "$$tmp" && mv -f "$$tmp" $(SYSTEMD_USER_DIR)/aira-ollama.service
	systemctl --user daemon-reload
	systemctl --user enable --now aira-ollama.service

install-no-intel: install-aira
	$(strip $(BINDIR)/aira install $(AIRA_INSTALL_BOARD_HOOKS_FLAG))

install: build-aira-bin
	@set -e; \
	if [ "$(AIRA_INSTALL_INTEL)" != "0" ]; then \
		$(MAKE) install-intel; \
		$(MAKE) install-aira; \
		if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then \
			$(MAKE) install-intel-service; \
		fi; \
	else \
		$(MAKE) install-aira; \
	fi
	$(strip $(BINDIR)/aira install $(AIRA_INSTALL_BOARD_HOOKS_FLAG))

test-intel:
	$(CARGO) test --manifest-path $(INTEL_MANIFEST) --all-targets

clippy-intel:
	$(CARGO) clippy --manifest-path $(INTEL_MANIFEST) --all-targets -- -D warnings

dist-intel:
	@mkdir -p $(DIST_DIR)
	$(CARGO) build --release --manifest-path $(INTEL_MANIFEST) --bin aira-intel
	@out="$(DIST_DIR)/aira-intel-linux-$(INTEL_DIST_ARCH)"; \
	echo "staging $$out"; \
	cp rust/aira-intel/target/release/aira-intel "$$out"; \
	sha256sum "$$out" > "$$out.sha256"; \
	file "$$out"
