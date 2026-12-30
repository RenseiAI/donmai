.PHONY: build run run-mock run-status run-status-mock test test-podman ship release test-tagged test-shim-overlap test-attach-v1-compat verify-operational-payload-provenance verify-operational-payload-provenance-artifact verify-operational-payload-provenance-empty-cache warm-operational-payload-provenance-cache lint fmt vuln coverage clean release-dry-run generate verify-generated guard guard-report hooks hooks-test

BUILD_DIR := bin
LDFLAGS := -ldflags="-s -w"

build:
	go build $(LDFLAGS) -o $(BUILD_DIR)/donmai ./cmd/donmai

# hooks wires this repo's git hooks (currently: .githooks/pre-commit, the
# main-commit guard) via core.hooksPath. Also runs automatically from
# scripts/create-worktree.sh and the SessionStart refresh-worktree.sh hook —
# this target is for a manual/explicit install (e.g. a fresh clone that
# hasn't run either of those yet).
hooks:
	bash scripts/install-git-hooks.sh

# hooks-test exercises scripts/create-worktree.sh + .githooks/pre-commit
# against a throwaway sandbox repo (never this one). Not part of `make test`
# (Go) — this is a bash/git integration suite for the worktree tooling.
hooks-test:
	bash scripts/create-worktree.test.sh

run: build
	./$(BUILD_DIR)/donmai dashboard

run-mock: build
	./$(BUILD_DIR)/donmai dashboard --mock

run-status: build
	./$(BUILD_DIR)/donmai status

run-status-mock: build
	./$(BUILD_DIR)/donmai status --mock

test:
	go test -race ./...

# test-podman runs the suite in a Linux podman container, the way CI runs it.
# On a macOS host with a live daemon, prefer it to `make test`: the daemon
# install/uninstall tests cannot reach the host's launchd service there.
# The largest packages can need more than Go's default of 10 minutes under
# -race, so the limit is 20, as in the test gate of `make ship`.
test-podman:
	./scripts/podman-go-test.sh -race -timeout 20m ./...

# ship and release are the fast lane (RELEASING.md "Fast lane"); both refuse
# unless the organization FAST_LANE variable is on. ship lands this worktree's
# branch on main as one gated, attested commit and never tags. release is the
# once-a-day release train: it prepares the CHANGELOG, lands that commit the
# same way, tags it and watches the publishers. DRY_RUN=1 checks and previews
# either without changing anything.
#
# Values reach the script through the environment ("$$TITLE"), so the shell,
# not make, quotes them: a title may hold quotes or backticks (make itself still
# expands `$`, so write `$$` for a literal one).
# Only values given on the make command line count: a VERSION or TITLE left
# in the caller's environment never reaches the script.
FAST_LANE_SH ?= ./scripts/fast-lane.sh
fast_lane_arg = $(if $(filter command line,$(origin $(1))),$($(1)))
FAST_LANE_COMMON = $(if $(filter 1 true yes,$(call fast_lane_arg,FULL)),--full) \
	$(if $(filter 1 true yes,$(call fast_lane_arg,DRY_RUN)),--dry-run)

ship:
	$(FAST_LANE_SH) ship $(strip $(if $(call fast_lane_arg,TITLE),--title "$$TITLE") $(FAST_LANE_COMMON))

release:
	$(FAST_LANE_SH) release $(strip $(if $(call fast_lane_arg,VERSION),--version "$$VERSION") \
		$(if $(call fast_lane_arg,TAGGER),--tagger "$$TAGGER") $(FAST_LANE_COMMON) \
		$(if $(filter 1 true yes,$(call fast_lane_arg,NO_WATCH)),--no-watch))

# test-tagged type-checks every build-tag-gated test file in the repo.
#
# A `_test.go` behind `//go:build sometag` is invisible to `go test ./...` and
# `go build ./...` — not run, not compiled, not even syntax-checked. Without
# this target the suite stays green while those files rot.
#
# Compilation is the honest bar: these suites need live harnesses/services CI
# cannot provide, but bit-rot (a renamed symbol, a changed signature) is what
# actually kills them, and that surfaces the moment they are type-checked.
#
# The tag list is spelled out literally, never behind a $(VAR): the guard in
# `internal/testregistration` reads the text the toolchain will really receive,
# so an indirection is exactly where drift would hide. That guard runs under
# `make test` and fails the moment a tag appears on disk without appearing
# here — so this list cannot silently fall behind.
#
# GOWORK=off mirrors the OSS-standalone lane and keeps this runnable from a
# linked worktree the org go.work does not enumerate.
test-tagged:
	GOWORK=off go vet -tags "f28_integration,runner_integration,runtime_integration,integration,codex_integration,stophookspike,pi_scale_load,launchd_smoke" ./...

# Builds shim sides from the released v0.68.1 (selected v1) and v0.68.2
# (selected v2) source commits in isolated modules, then drives both with this
# checkout's controller.
test-shim-overlap:
	bash scripts/test-session-shim-v1-overlap.sh

# Compares the current attach-v1 negotiation tokens, binary frame bytes, and
# complete frozen control registry against the released v0.68.2 artifact.
test-attach-v1-compat:
	bash scripts/test-attach-v1-v0682-compat.sh

# Replays a raw adversarial poll item through the exact pinned v0.72.2 commit
# archive. The temporary probe calls the release's daemon projection and runner
# digest directly, then byte-compares the resulting self-digested artifact.
# v0.72.2 has no vendor tree: the archived, blob-pinned go.mod/go.sum resolve
# normally and may fetch dependencies on a cold module cache.
verify-operational-payload-provenance:
	GOWORK=off go run ./cmd/operational-payload-provenance

# Verifies the committed artifact's schema, release/source pins, byte digests,
# and self-digest only. It does not archive or execute the release source and
# is the offline Platform-consumer check.
verify-operational-payload-provenance-artifact:
	GOWORK=off go run ./cmd/operational-payload-provenance -check-artifact

# Uses fresh temporary Go build/module caches to prove the normal replay can
# resolve its exact go.mod/go.sum dependencies. This is network-enabled by
# design and should be used deliberately in CI or cache-warming jobs.
verify-operational-payload-provenance-empty-cache:
	GOWORK=off go run ./cmd/operational-payload-provenance -empty-cache-control

# A normal replay also runs `go mod download` against the pinned archive and
# warms the caller's module cache; it is the deterministic cache-warming path.
warm-operational-payload-provenance-cache: verify-operational-payload-provenance

# Lint on the release toolchain floor (go.mod), as CI's setup-go does: a newer
# local Go writes export data the pinned golangci-lint cannot read.
lint:
	GOTOOLCHAIN=go1.26.12 golangci-lint run

# `guard` stays fast and scoped to what you're about to commit: self-test
# (proves the rules still fire) + --staged (this change only). --all currently
# reports a large pre-existing residue this repo hasn't been curated against
# yet (see .guard-allowlist's header) — `make guard-report` runs it
# non-blocking so that residue stays visible without making ordinary commits
# red for content nobody touched. DEV_ABS_PATH carries no such residue (see
# .github/workflows/guard-b.yml's header) and CI additionally gates it with
# scripts/guard-b-diff-gate.sh scoped to the PR/push diff; its own self-test
# runs here too so a local `make guard` proves it before CI does.
guard:
	bash scripts/guard-b-lint-selftest.sh
	bash scripts/guard-b-diff-gate-selftest.sh
	bash scripts/guard-b-identity-lint-selftest.sh
	bash scripts/guard-b-lint.sh --staged
	bash scripts/guard-b-identity-lint.sh --staged
	bash scripts/check-no-inbound-attach.sh

guard-report:
	bash scripts/guard-b-lint.sh --all || true

fmt:
	gofumpt -w .

vuln:
	govulncheck ./...

coverage:
	go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

clean:
	rm -rf $(BUILD_DIR)/ coverage.out

# generate regenerates the two-axis capability matrix artifacts (matrix/*.json
# + matrix/registry_gen.go) from the live provider/endpoint Manifest()
# declarations. Output is deterministic (no timestamps); the parity test gates
# the committed files against a fresh regenerate.
#
# Run with GOWORK=off: the generator imports only in-module packages, so it
# resolves identically with and without the org go.work workspace, and this
# avoids the "directory prefix not in go.work" error when run from a worktree
# the org-level go.work does not enumerate.
generate:
	GOWORK=off go generate ./matrix/...
	GOWORK=off go generate ./internal/credentials/...
	GOWORK=off go generate ./executioncell

# verify-generated runs the matrix parity gate, canonical env-blocklist
# freshness check, and execution-cell schema/fixture digest + conformance gate.
# Run with GOWORK=off to mirror the OSS-standalone CI lane.
verify-generated:
	GOWORK=off go test -race ./matrix/... ./internal/credentials/... ./executioncell/...

# Local snapshot release (no publish, no signing). GoReleaser v2 snapshot mode
# skips publication but not custom sign pipes, so signing must be skipped
# explicitly. The macOS signing/notarize path still fires on tag-pushed CI.
# Use this to validate the build matrix and archive layout locally; for signed
# binaries, push a tag. Snapshot runs are version-only and never publish a cask
# or alter GitHub's Latest release.
release-dry-run:
	GOWORK=off GOTOOLCHAIN=go1.26.12 GORELEASER_PUBLISH_HOMEBREW=false GORELEASER_MAKE_LATEST=false goreleaser release --snapshot --clean --skip=sign
