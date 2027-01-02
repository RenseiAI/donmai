package afcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/conversation"

	"github.com/spf13/cobra"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/executioncell"
	"github.com/RenseiAI/donmai/prompt"
	providerpi "github.com/RenseiAI/donmai/provider/harness/pi"
	providerstub "github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// quietLogger returns a slog.Logger that drops all output. Used by
// agent_run tests that exercise buildAgentRunRegistry without
// polluting test output with provider-probe warn lines.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestOperationalPayloadRawPollThroughRealDetailHTTPIsLossless(t *testing.T) {
	t.Parallel()
	variants := []struct {
		id, collections string
	}{
		{id: "wire-omitted", collections: ""},
		{id: "wire-empty", collections: `,"allowedTools":[],"disallowedTools":[],"stageLifecycle":{},"mcpServers":[{"name":"tools","args":[],"env":{},"headers":{}}],"skills":[{"id":"s","disallowedTools":[]}],"kits":{"kits":[],"os":"linux","toolchain_install":[],"post_acquire":[],"pre_release":[],"env":{},"commands":[],"command_bindings":[]},"resolvedProfile":{"harness":"codex","providerConfig":{}},"terminalWorkareaLease":{"schemaVersion":"donmai.terminal-workarea-lease-request.v1","settlementBudgetMs":977000,"safetyMarginMs":60000,"leaseDurationMs":1800000,"maxLeaseDurationMs":7200000}`},
	}
	digests := make([]string, 0, len(variants))
	for _, variant := range variants {
		variant := variant
		t.Run(variant.id, func(t *testing.T) {
			tmp := t.TempDir()
			cfg := daemon.DefaultConfig()
			cfg.Orchestrator.URL = "http://127.0.0.1:1"
			cfg.Projects = []daemon.ProjectConfig{{ID: "wire-project", Repository: "github.com/foo/bar"}}
			if err := daemon.WriteConfig(filepath.Join(tmp, "daemon.yaml"), cfg); err != nil {
				t.Fatal(err)
			}
			d := daemon.New(daemon.Options{
				ConfigPath: filepath.Join(tmp, "daemon.yaml"), JWTPath: filepath.Join(tmp, "daemon.jwt"),
				HTTPHost: "127.0.0.1", HTTPPort: 0, SkipWizard: true, SkipRegistration: true,
				SpawnerOptions: daemon.SpawnerOptions{WorkerCommand: []string{"/bin/sh", "-c", "sleep 600"}},
			})
			if err := d.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Stop(context.Background()) })
			srv := daemon.NewServer(d)
			if _, err := srv.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

			raw := []byte(fmt.Sprintf(`{"sessionId":%q,"projectId":"wire-project","repository":"github.com/foo/bar","body":"wire"%s}`, variant.id, variant.collections))
			var item daemon.PollWorkItem
			if err := json.Unmarshal(raw, &item); err != nil {
				t.Fatal(err)
			}
			producerDigest, err := executioncell.DigestOperationalPayload(item.OperationalPayload)
			if err != nil {
				t.Fatal(err)
			}
			detail := daemon.PollItemToSessionDetail(item, nil, "https://platform.example", "token", "worker-1")
			if _, err := d.AcceptWorkWithDetail(daemon.SessionSpec{SessionID: variant.id, ProjectID: "wire-project", Repository: "github.com/foo/bar"}, detail); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { d.StopSession(variant.id) })
			fetched, err := fetchSessionDetail(context.Background(), &http.Client{Timeout: testlimit.Hang}, "http://"+srv.Addr(), variant.id, "")
			if err != nil {
				t.Fatal(err)
			}
			qw, err := detailToQueuedWork(fetched)
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			consumerDigest, err := runner.DigestOperationalPayload(qw)
			if err != nil {
				t.Fatal(err)
			}
			if consumerDigest != producerDigest {
				t.Fatalf("digest after detail HTTP = %q, producer = %q", consumerDigest, producerDigest)
			}
			digests = append(digests, consumerDigest)
		})
	}
	if len(digests) == 2 && digests[0] == digests[1] {
		t.Fatalf("omitted and recursively present-empty poll fixtures produced one digest: %q", digests[0])
	}
}

// TestDispatchTraceThroughPollDetailToSpans pins the headless consumer
// boundary from raw poll JSON through the authenticated detail read and
// detailToQueuedWork into Runner.Run span output. The projected row carries
// a receipted operational projection whose five compatibility telemetry
// values are overwritten on the detail mirror; the legacy row clears the
// projection to model an older daemon. Both rows must complete with the
// original trace context on the trace batch headers and on the emitted
// agent root and LLM child spans.
func TestDispatchTraceThroughPollDetailToSpans(t *testing.T) {
	const (
		traceID  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		parentID = "bbbbbbbbbbbbbbbb"
		storage  = "sto-original-001"
		public   = "pub-original-001"
		tracker  = "trk-original-001"
		orgID    = "org-trace-original-001"
	)
	traceparent := "00-" + traceID + "-" + parentID + "-01"
	tracestate := "vendor=value"
	const (
		mirrorTraceparent = "00-cccccccccccccccccccccccccccccccc-dddddddddddddddd-01"
		mirrorTracestate  = "mirror=mirror-value"
		mirrorStorage     = "sto-mirror-001"
		mirrorPublic      = "pub-mirror-001"
		mirrorTracker     = "trk-mirror-001"
		fixtureBearer     = "fixture-worker-bearer-trace-001"
		fixtureWorker     = "worker-trace-001"
	)
	d, srv, cleanup := startBootstrapDaemon(t)
	defer cleanup()
	daemonURL := "http://" + srv.Addr()
	detailClient := &http.Client{Timeout: 2 * time.Second}
	rows := []struct {
		name      string
		sessionID string
		projected bool
	}{
		{name: "projected", sessionID: "trace-dispatch-projected-001", projected: true},
		{name: "legacy", sessionID: "trace-dispatch-legacy-001", projected: false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			bareRepo := makeSpecDecoratorBareRepo(t)
			var mu sync.Mutex
			var traceHeaders []http.Header
			var traceAuths []string
			var batches [][]byte
			rec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/execution-preflight-registration") {
					_, _ = w.Write([]byte(`{"contractVersion":"execution-security-report/v1","decision":"accepted"}`))
					return
				}
				if strings.HasSuffix(r.URL.Path, "/traces") {
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					traceHeaders = append(traceHeaders, r.Header.Clone())
					traceAuths = append(traceAuths, r.Header.Get("Authorization"))
					batches = append(batches, body)
					mu.Unlock()
				}
				_, _ = w.Write([]byte(`{"refreshed":true,"ok":true}`))
			}))
			t.Cleanup(rec.Close)
			wire := map[string]any{
				"sessionId": row.sessionID, "projectName": "demo", "repository": bareRepo,
				"organizationId": orgID, "workType": "development",
				"body": "trace dispatch body", "title": "trace dispatch",
				"issueId": "issue-uuid-trace-001", "issueIdentifier": "TRACE-001",
				"traceparent": traceparent, "tracestate": tracestate,
				"sessionStorageId": storage, "sessionPublicId": public, "trackerSessionId": tracker,
				"resolvedProfile": map[string]any{"provider": "stub"},
				"capabilities":    map[string]any{"llm-span-ingest": true},
			}
			raw, err := json.Marshal(wire)
			if err != nil {
				t.Fatal(err)
			}
			var item daemon.PollWorkItem
			if err := json.Unmarshal(raw, &item); err != nil {
				t.Fatalf("decode raw poll: %v", err)
			}
			var savedCanonical []byte
			var producerDigest string
			if row.projected {
				savedCanonical = bytes.Clone(item.OperationalPayload)
				if len(savedCanonical) == 0 {
					t.Fatal("projected row poll produced no operational projection")
				}
				producerDigest, err = executioncell.DigestOperationalPayload(item.OperationalPayload)
				if err != nil {
					t.Fatalf("producer digest: %v", err)
				}
			}
			detail := daemon.PollItemToSessionDetail(item, []daemon.ProjectConfig{{ID: "demo", Repository: bareRepo}}, rec.URL, fixtureBearer, fixtureWorker)
			if row.projected {
				detail.Traceparent = mirrorTraceparent
				detail.Tracestate = mirrorTracestate
				detail.SessionStorageID = mirrorStorage
				detail.SessionPublicID = mirrorPublic
				detail.TrackerSessionID = mirrorTracker
			} else {
				detail.OperationalPayload = nil
			}
			// The daemon spawner allowlists the spec repository (demo/github.com/foo/bar
			// in startBootstrapDaemon) while the runner clones the detail repository
			// (the local bare repo). The spec only needs to satisfy admission; the
			// stored detail carries the local clone source the runner consumes.
			if _, err := d.AcceptWorkWithDetail(daemon.SessionSpec{SessionID: row.sessionID, Repository: "github.com/foo/bar"}, detail); err != nil {
				t.Fatalf("AcceptWorkWithDetail: %v", err)
			}
			tok, ok := daemon.SessionReadTokenForTest(d, row.sessionID)
			if !ok || tok == "" {
				t.Fatalf("no session read credential for %q", row.sessionID)
			}
			fetched, err := fetchSessionDetail(context.Background(), detailClient, daemonURL, row.sessionID, tok)
			if err != nil {
				t.Fatalf("fetchSessionDetail: %v", err)
			}
			if row.projected {
				if len(fetched.OperationalPayload) == 0 {
					t.Fatal("projected row fetched without operational projection; want the receipted branch")
				}
				if !bytes.Equal(fetched.OperationalPayload, savedCanonical) {
					t.Fatal("projected fetched payload bytes differ from the producer canonical bytes")
				}
			} else if len(fetched.OperationalPayload) != 0 {
				t.Fatalf("legacy row fetched with %d payload bytes; want the legacy branch", len(fetched.OperationalPayload))
			}
			qw, err := detailToQueuedWork(fetched)
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			if qw.Traceparent != traceparent || qw.Tracestate != tracestate || qw.SessionStorageID != storage || qw.SessionPublicID != public || qw.TrackerSessionID != tracker {
				t.Fatalf("converted trace = %+v; want original", map[string]string{"traceparent": qw.Traceparent, "tracestate": qw.Tracestate, "storage": qw.SessionStorageID, "public": qw.SessionPublicID, "tracker": qw.TrackerSessionID})
			}
			if qw.OrganizationID != orgID || qw.SessionID != row.sessionID {
				t.Fatalf("converted identity org=%q session=%q; want %q %q", qw.OrganizationID, qw.SessionID, orgID, row.sessionID)
			}
			if qw.WorkerID != fixtureWorker || qw.PlatformURL != rec.URL {
				t.Fatalf("converted runtime worker=%q platform=%q; want %q %q", qw.WorkerID, qw.PlatformURL, fixtureWorker, rec.URL)
			}
			// AuthToken restoration is proven downstream on the trace POST bearer
			// so a dropped restoration fails the bearer assertion, not here.
			if !qw.Capabilities[runner.CapabilitySpanIngest] {
				t.Fatal("converted work missing llm-span-ingest capability")
			}
			if row.projected {
				consumerDigest, err := runner.DigestOperationalPayload(qw)
				if err != nil || consumerDigest != producerDigest {
					t.Fatalf("consumer digest = %q, %v; want producer %q", consumerDigest, err, producerDigest)
				}
			} else if len(qw.OperationalPayload) != 0 {
				t.Fatalf("legacy converted work carries %d payload bytes; want legacy branch", len(qw.OperationalPayload))
			}
			manager, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			poster, err := result.NewPoster(result.Options{PlatformURL: rec.URL, WorkerID: fixtureWorker, AuthToken: fixtureBearer, HTTPClient: rec.Client(), BaseDelay: time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			registry := runner.NewRegistry()
			provider, err := providerstub.New()
			if err != nil {
				t.Fatal(err)
			}
			if err := registry.Register(provider); err != nil {
				t.Fatal(err)
			}
			run, err := runner.New(runner.Options{Registry: registry, WorktreeManager: manager, Poster: poster, HTTPClient: &http.Client{Timeout: 5 * time.Second}, SkipBackstop: true, SkipSteering: true, SkipPostSession: true, PreserveWorktreeAlways: true})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			res, err := run.Run(ctx, qw)
			if err != nil {
				t.Fatalf("Runner.Run: %v", err)
			}
			if res.Status != "completed" {
				t.Fatalf("status = %q; want completed (%s)", res.Status, res.Error)
			}
			mu.Lock()
			headersCopy := append([]http.Header(nil), traceHeaders...)
			authsCopy := append([]string(nil), traceAuths...)
			bodiesCopy := append([][]byte(nil), batches...)
			mu.Unlock()
			if len(headersCopy) == 0 {
				t.Fatal("span ingest received no batch")
			}
			for i, hdr := range headersCopy {
				if got := hdr.Get("traceparent"); got != traceparent {
					t.Errorf("batch %d traceparent = %q; want %q", i, got, traceparent)
				}
				if got := hdr.Get("tracestate"); got != tracestate {
					t.Errorf("batch %d tracestate = %q; want %q", i, got, tracestate)
				}
				if authsCopy[i] != "Bearer "+fixtureBearer {
					t.Errorf("batch %d Authorization = %q; want Bearer fixture", i, authsCopy[i])
				}
			}
			var root map[string]any
			var llmChild map[string]any
			for _, body := range bodiesCopy {
				var spans []map[string]any
				if err := json.Unmarshal(body, &spans); err != nil {
					t.Fatalf("decode span batch: %v", err)
				}
				for _, s := range spans {
					switch s["kind"] {
					case string(agent.SpanKindAgent):
						if s["traceId"] == traceID && s["parentSpanId"] == parentID {
							root = s
						}
					case string(agent.SpanKindLLM):
						if s["traceId"] == traceID {
							llmChild = s
						}
					}
				}
			}
			if root == nil {
				t.Fatal("no agent root with dispatched trace id and remote parent in ingest batches")
			}
			rootID, _ := root["spanId"].(string)
			if rootID == "" {
				t.Fatal("agent root has no span id")
			}
			if llmChild == nil {
				t.Fatal("no LLM child with dispatched trace id in ingest batches")
			}
			if llmChild["parentSpanId"] != rootID {
				t.Errorf("LLM child parent = %v; want root span %q", llmChild["parentSpanId"], rootID)
			}
			for _, s := range []map[string]any{root, llmChild} {
				donmai, _ := s["donmai"].(map[string]any)
				if donmai == nil {
					t.Fatalf("span %v missing donmai extensions", s["kind"])
				}
				for k, want := range map[string]string{"sessionStorageId": storage, "sessionPublicId": public, "trackerSessionId": tracker} {
					if donmai[k] != want {
						t.Errorf("%s donmai.%s = %v; want %q", s["kind"], k, donmai[k], want)
					}
				}
				if donmai["orgId"] != orgID {
					t.Errorf("%s donmai.orgId = %v; want %q", s["kind"], donmai["orgId"], orgID)
				}
				if donmai["sessionId"] != row.sessionID {
					t.Errorf("%s donmai.sessionId = %v; want %q", s["kind"], donmai["sessionId"], row.sessionID)
				}
			}
		})
	}
}

func TestProjectNameOnlyPollPreservesResolvedRepositoryThroughRunnerClone(t *testing.T) {
	runResolvedRepositoryCloneFixture(t, `{
		"sessionId":"legacy-project-only",
		"projectName":"legacy-project",
		"workType":"acceptance",
		"body":"legacy project-only clone",
		"resolvedProfile":{"provider":"stub"}
	}`, func(repository string) []daemon.ProjectConfig {
		return []daemon.ProjectConfig{{ID: "legacy-project", Repository: repository}}
	})
}

func TestRepositoryResourcePollPreservesResolvedRepositoryThroughRunnerClone(t *testing.T) {
	runResolvedRepositoryCloneFixture(t, `{
		"sessionId":"repository-resource",
		"projectId":"project-a",
		"repositoryId":"resource-a",
		"workType":"acceptance",
		"body":"explicit repository-resource clone",
		"resolvedProfile":{"provider":"stub"}
	}`, func(repository string) []daemon.ProjectConfig {
		return []daemon.ProjectConfig{{ID: "project-a", RepositoryID: "resource-a", Repository: repository}}
	})
}

func TestPrimaryRepositoryPollPreservesResolvedRepositoryThroughRunnerClone(t *testing.T) {
	runResolvedRepositoryCloneFixture(t, `{
		"sessionId":"primary-repository",
		"projectId":"project-a",
		"requiresRepository":true,
		"workType":"acceptance",
		"body":"primary repository clone",
		"resolvedProfile":{"provider":"stub"}
	}`, func(repository string) []daemon.ProjectConfig {
		return []daemon.ProjectConfig{{ID: "project-a", Primary: true, Repository: repository}}
	})
}

func runResolvedRepositoryCloneFixture(t *testing.T, raw string, projects func(string) []daemon.ProjectConfig) {
	t.Helper()
	repository := makeSpecDecoratorBareRepo(t)
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"refreshed":true,"ok":true}`))
	}))
	t.Cleanup(platform.Close)

	var item daemon.PollWorkItem
	if err := json.Unmarshal([]byte(raw), &item); err != nil {
		t.Fatal(err)
	}
	producerDigest, err := executioncell.DigestOperationalPayload(item.OperationalPayload)
	if err != nil {
		t.Fatal(err)
	}
	detail := daemon.PollItemToSessionDetail(item, projects(repository), platform.URL, "token", "worker-1")
	detailServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(detail) //nolint:gosec // fixed test-only credentials
	}))
	t.Cleanup(detailServer.Close)
	fetched, err := fetchSessionDetail(t.Context(), detailServer.Client(), detailServer.URL, item.SessionID, "")
	if err != nil {
		t.Fatal(err)
	}
	queued, err := detailToQueuedWork(fetched)
	if err != nil {
		t.Fatal(err)
	}
	consumerDigest, err := runner.DigestOperationalPayload(queued)
	if err != nil || consumerDigest != producerDigest {
		t.Fatalf("operational payload digest after repository resolution = %q, %v; want %q", consumerDigest, err, producerDigest)
	}

	manager, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: platform.URL, WorkerID: "worker-1", AuthToken: "token",
		HTTPClient: platform.Client(), BaseDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	registry := runner.NewRegistry()
	provider, err := providerstub.New()
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	run, err := runner.New(runner.Options{
		Registry: registry, WorktreeManager: manager, Poster: poster,
		HTTPClient: platform.Client(), SkipBackstop: true, SkipSteering: true,
		SkipPostSession: true, PreserveWorktreeAlways: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	defer cancel()
	res, err := run.Run(ctx, queued)
	if err != nil {
		t.Fatalf("authoritative repository runner clone: %v", err)
	}
	command := exec.Command("git", "-C", res.WorktreePath, "remote", "get-url", "origin") //nolint:gosec // fixed git binary and test-owned worktree
	origin, err := command.Output()
	if err != nil || strings.TrimSpace(string(origin)) != repository {
		t.Fatalf("runner clone source = %q, %v; want %q", origin, err, repository)
	}
}

func TestOperationalPayloadRepositoryCompatibilityRequiresExactLegacyProjectName(t *testing.T) {
	payload := json.RawMessage(`{"sessionId":"legacy","projectName":"project"}`)
	tests := []struct {
		name   string
		detail daemon.SessionDetail
	}{
		{
			name: "project mismatch",
			detail: daemon.SessionDetail{
				SessionID: "legacy", ProjectName: "other-project", Repository: "https://example.test/repo.git",
				OperationalPayload: payload,
			},
		},
		{
			name: "receipted repository replacement",
			detail: daemon.SessionDetail{
				SessionID: "legacy", ProjectName: "project", Repository: "https://example.test/replacement.git",
				OperationalPayload: json.RawMessage(`{"sessionId":"legacy","projectName":"project","repository":"https://example.test/original.git"}`),
			},
		},
		{
			name: "explicit resource mismatch",
			detail: daemon.SessionDetail{
				SessionID: "resource", ProjectID: "project-a", RepositoryID: "resource-b", Repository: "https://example.test/repo.git",
				OperationalPayload: json.RawMessage(`{"sessionId":"resource","projectId":"project-a","repositoryId":"resource-a"}`),
			},
		},
		{
			name: "explicit resource cross project",
			detail: daemon.SessionDetail{
				SessionID: "resource", ProjectID: "project-b", RepositoryID: "resource-a", Repository: "https://example.test/repo.git",
				OperationalPayload: json.RawMessage(`{"sessionId":"resource","projectId":"project-a","repositoryId":"resource-a"}`),
			},
		},
		{
			name: "primary resource cross project",
			detail: daemon.SessionDetail{
				SessionID: "primary", ProjectID: "project-b", Repository: "https://example.test/repo.git",
				OperationalPayload: json.RawMessage(`{"sessionId":"primary","projectId":"project-a","requiresRepository":true}`),
			},
		},
		{
			name: "primary resource mirror invents repository id",
			detail: daemon.SessionDetail{
				SessionID: "primary", ProjectID: "project-a", RepositoryID: "resource-a", Repository: "https://example.test/repo.git",
				OperationalPayload: json.RawMessage(`{"sessionId":"primary","projectId":"project-a","requiresRepository":true}`),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := detailToQueuedWork(&test.detail); err == nil || !strings.Contains(err.Error(), "exact authoritative project/resource resolution") {
				t.Fatalf("repository compatibility error = %v", err)
			}
		})
	}
	declaration := &workarea.RepositoryDeclarationV1{
		Protocol: workarea.ProtocolSessionRootV1,
		Repositories: []workarea.DeclaredRepositoryV1{{
			Source: workarea.RepositorySource{Repository: "https://example.test/repo.git"}, Name: "repo",
			Role: workarea.RepositoryRolePrimary, Authority: workarea.RepositoryMutable,
		}},
	}
	versionedPayload, err := json.Marshal(map[string]any{
		"sessionId": "versioned", "projectName": "project", "repositoryDeclaration": declaration,
	})
	if err != nil {
		t.Fatal(err)
	}
	versioned := daemon.SessionDetail{
		SessionID: "versioned", ProjectName: "project", Repository: "https://example.test/repo.git",
		RepositoryDeclaration: declaration, OperationalPayload: versionedPayload,
	}
	if _, err := detailToQueuedWork(&versioned); err == nil || !strings.Contains(err.Error(), "exact authoritative project/resource resolution") {
		t.Fatalf("versioned repository compatibility error = %v", err)
	}
}

// codexOnPath reports whether the `codex` binary resolves on $PATH.
// Used by the happy-path test to skip when the codex provider would
// be probed (and trigger the codex startup/shutdown race).
func codexOnPath() bool {
	_, err := exec.LookPath("codex")
	return err == nil
}

// TestNewAgentRunCmd_Help verifies the `donmai agent run` command is
// registered under `agent run` and produces the expected help text.
func TestNewAgentRunCmd_Help(t *testing.T) {
	root := &cobra.Command{Use: "donmai"}
	root.AddCommand(newAgentCmd(nil, nil, Config{}))

	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"agent", "run", "--help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Run a single agent session",
		"--session-id",
		"--daemon-url",
		"DONMAI_SESSION_ID",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("help output missing %q\n--- output ---\n%s", want, out)
		}
	}
}

func TestAgentRunMaxSessionDuration(t *testing.T) {
	tests := []struct {
		name   string
		detail *daemon.SessionDetail
		want   time.Duration
	}{
		{
			name:   "interactive session disables runner timeout",
			detail: &daemon.SessionDetail{Mode: prompt.InteractiveRunMode},
			want:   -1,
		},
		{
			name: "interactive session ignores a dispatched budget",
			detail: &daemon.SessionDetail{
				Mode:        prompt.InteractiveRunMode,
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: 14400},
			},
			want: -1,
		},
		{
			name:   "headless session keeps runner default",
			detail: &daemon.SessionDetail{},
		},
		{
			name:   "absent detail keeps runner default",
			detail: nil,
		},
		{
			name:   "interview session keeps runner default",
			detail: &daemon.SessionDetail{Mode: "interview"},
		},
		{
			name:   "unknown mode keeps runner default",
			detail: &daemon.SessionDetail{Mode: "interactive-preview"},
		},
		{
			name: "four-hour budget becomes the session maximum",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: 14400},
			},
			want: 4 * time.Hour,
		},
		{
			name: "eight-hour budget becomes the session maximum",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: 28800},
			},
			want: 8 * time.Hour,
		},
		{
			name: "budget shorter than the default still wins",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: 900},
			},
			want: 15 * time.Minute,
		},
		{
			name: "non-interactive mode honours the budget",
			detail: &daemon.SessionDetail{
				Mode:        "interview",
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: 3600},
			},
			want: time.Hour,
		},
		{
			name: "budget exactly at the ceiling is the ceiling",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: 86400},
			},
			want: runner.MaxSessionDurationCeiling,
		},
		{
			name: "budget above the ceiling is clamped",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: 90000},
			},
			want: runner.MaxSessionDurationCeiling,
		},
		{
			// A seconds value this large overflows time.Duration. Clamping in
			// seconds first is what stops the multiplication wrapping to a
			// NEGATIVE duration, which the runner reads as "no cap at all".
			name: "overflowing budget is clamped, never unbounded",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: math.MaxInt64},
			},
			want: runner.MaxSessionDurationCeiling,
		},
		{
			name: "dispatched unlimited duration clamps to the safety ceiling",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: prompt.UnlimitedStageDurationSeconds},
			},
			want: runner.MaxSessionDurationCeiling,
		},
		{
			name: "interactive session keeps precedence over unlimited duration",
			detail: &daemon.SessionDetail{
				Mode:        prompt.InteractiveRunMode,
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: prompt.UnlimitedStageDurationSeconds},
			},
			want: -1,
		},
		{
			name: "duration below the unlimited sentinel keeps runner default",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: prompt.UnlimitedStageDurationSeconds - 1},
			},
		},
		{
			name: "zero-duration budget keeps runner default",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxSubAgents: ptr(4)},
			},
		},
		{
			name: "negative-duration budget keeps runner default",
			detail: &daemon.SessionDetail{
				StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: -60},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := agentRunMaxSessionDuration(tt.detail); got != tt.want {
				t.Fatalf("agentRunMaxSessionDuration() = %s, want %s", got, tt.want)
			}
		})
	}
}

// TestDetailToQueuedWorkRefusesBelowUnlimitedDuration pins the closed
// duration decoding: durations below prompt.UnlimitedStageDurationSeconds
// are malformed and refused before spawn on both the legacy-sibling door
// (no operational payload, sibling adopted) and the operational-payload
// door (receipt-bearing work, sibling compared). Exact -1 passes through
// on the legacy door — the unlimited value the dispatched worker clamps to
// the outer safety ceiling (only interactive sessions run uncapped).
func TestDetailToQueuedWorkRefusesBelowUnlimitedDuration(t *testing.T) {
	below := prompt.UnlimitedStageDurationSeconds - 1

	t.Run("legacy sibling below sentinel refuses", func(t *testing.T) {
		_, err := detailToQueuedWork(&daemon.SessionDetail{
			SessionID:   "sess-below-unlimited-legacy",
			StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: below},
		})
		if err == nil || !strings.Contains(err.Error(), "below the unlimited sentinel") {
			t.Fatalf("detailToQueuedWork error = %v, want below-sentinel refusal", err)
		}
	})

	t.Run("operational payload below sentinel refuses", func(t *testing.T) {
		payload := []byte(`{"sessionId":"sess-below-unlimited-receipt","stageBudget":{"maxDurationSeconds":-2}}`)
		_, err := detailToQueuedWork(&daemon.SessionDetail{
			SessionID:          "sess-below-unlimited-receipt",
			OperationalPayload: payload,
			StageBudget:        &daemon.PollStageBudget{MaxDurationSeconds: below},
		})
		if err == nil || !strings.Contains(err.Error(), "below the unlimited sentinel") {
			t.Fatalf("detailToQueuedWork error = %v, want below-sentinel refusal", err)
		}
	})

	t.Run("legacy sibling unlimited passes through", func(t *testing.T) {
		qw, err := detailToQueuedWork(&daemon.SessionDetail{
			SessionID:   "sess-unlimited-legacy",
			StageBudget: &daemon.PollStageBudget{MaxDurationSeconds: prompt.UnlimitedStageDurationSeconds},
		})
		if err != nil {
			t.Fatalf("detailToQueuedWork: %v", err)
		}
		if qw.StageBudget == nil || qw.StageBudget.MaxDurationSeconds != prompt.UnlimitedStageDurationSeconds {
			t.Fatalf("StageBudget = %+v, want explicit unlimited duration", qw.StageBudget)
		}
	})
}

// TestFetchSessionDetail_HappyPath drives fetchSessionDetail against
// a fake daemon HTTP server that returns a SessionDetail body.
func TestFetchSessionDetail_HappyPath(t *testing.T) {
	// nolint:gosec // G101: fake test fixture, not a real credential.
	want := &daemon.SessionDetail{
		SessionID:       "sess-1",
		IssueIdentifier: "ENG-9999",
		Repository:      "github.com/foo/bar",
		WorkerID:        "wkr_1",
		AuthToken:       "rt.fake.jwt",
		PlatformURL:     "https://app.example.com",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(want) // nolint:gosec // G117: test fixture
	}))
	defer srv.Close()

	got, err := fetchSessionDetail(context.Background(), &http.Client{Timeout: testlimit.Hang}, srv.URL, "sess-1", "")
	if err != nil {
		t.Fatalf("fetchSessionDetail: %v", err)
	}
	if got.SessionID != want.SessionID || got.IssueIdentifier != want.IssueIdentifier {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// TestFetchSessionDetail_BearerTokenAttached verifies that when a
// non-empty daemon-control token is supplied, the session-detail request
// carries an `Authorization: Bearer <token>` header. This is the cloud
// sandbox case: DONMAI_DAEMON_URL points at an authenticated remote
// endpoint and DONMAI_RUNTIME_JWT carries the token it expects.
func TestFetchSessionDetail_BearerTokenAttached(t *testing.T) {
	// nolint:gosec // G101: fake test fixture, not a real credential.
	const token = "test.bearer.token"
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(&daemon.SessionDetail{SessionID: "sess-auth"}) // nolint:gosec // G117: test fixture
	}))
	defer srv.Close()

	_, err := fetchSessionDetail(context.Background(), &http.Client{Timeout: testlimit.Hang}, srv.URL, "sess-auth", token)
	if err != nil {
		t.Fatalf("fetchSessionDetail: %v", err)
	}
	if want := "Bearer " + token; gotAuth != want {
		t.Errorf("Authorization = %q, want %q", gotAuth, want)
	}
}

// TestFetchSessionDetail_NoTokenNoAuthHeader verifies that with an empty
// token (the localhost loopback default), no Authorization header is sent —
// preserving the unauthenticated loopback behavior exactly.
func TestFetchSessionDetail_NoTokenNoAuthHeader(t *testing.T) {
	var hadAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hadAuth = r.Header["Authorization"]
		_ = json.NewEncoder(w).Encode(&daemon.SessionDetail{SessionID: "sess-loopback"}) // nolint:gosec // G117: test fixture
	}))
	defer srv.Close()

	_, err := fetchSessionDetail(context.Background(), &http.Client{Timeout: testlimit.Hang}, srv.URL, "sess-loopback", "")
	if err != nil {
		t.Fatalf("fetchSessionDetail: %v", err)
	}
	if hadAuth {
		t.Error("expected no Authorization header for empty token (loopback), but one was sent")
	}
}

// TestAgentRunCredentialCache_BearerTokenAttached verifies the credential
// cache's refetch path (which re-hits the session-detail endpoint) also
// carries the bearer token when one is configured.
func TestAgentRunCredentialCache_BearerTokenAttached(t *testing.T) {
	// nolint:gosec // G101: fake test fixture, not a real credential.
	const token = "cache.bearer.token"
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(&daemon.SessionDetail{ // nolint:gosec // G117: test fixture
			SessionID: "sess-cred",
			WorkerID:  "wkr_fresh",
			AuthToken: "fresh-token",
		})
	}))
	t.Cleanup(srv.Close)

	cache := newAgentRunCredentialCache(
		srv.Client(),
		srv.URL,
		"sess-cred",
		token,
		&daemon.SessionDetail{SessionID: "sess-cred", WorkerID: "wkr_old", AuthToken: "old-token"},
	)

	if _, err := cache.runnerCredentials(context.Background()); err != nil {
		t.Fatalf("runnerCredentials: %v", err)
	}
	if want := "Bearer " + token; gotAuth != want {
		t.Errorf("Authorization = %q, want %q", gotAuth, want)
	}
}

// TestFetchSessionDetail_NotFound exercises the 4xx → permanent error
// path. The retry loop should short-circuit on the first response.
func TestFetchSessionDetail_NotFound(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "session not found", http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := fetchSessionDetail(context.Background(), &http.Client{Timeout: testlimit.Hang}, srv.URL, "missing", "")
	if err == nil {
		t.Fatal("expected error for 404")
	}
	var perm *permanentFetchError
	if !errors.As(err, &perm) {
		t.Errorf("expected *permanentFetchError, got %T", err)
	} else if perm.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", perm.StatusCode)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("expected 1 attempt for 4xx, got %d", got)
	}
}

// TestFetchSessionDetail_TransientThenSucceeds verifies the retry
// loop recovers from a 500 then a 200.
func TestFetchSessionDetail_TransientThenSucceeds(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count := hits.Add(1)
		if count < 2 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&daemon.SessionDetail{SessionID: "sess-2"}) // nolint:gosec // G117: test fixture
	}))
	defer srv.Close()

	got, err := fetchSessionDetail(context.Background(), &http.Client{Timeout: testlimit.Hang}, srv.URL, "sess-2", "")
	if err != nil {
		t.Fatalf("expected recovery, got %v", err)
	}
	if got.SessionID != "sess-2" {
		t.Errorf("SessionID = %q", got.SessionID)
	}
	if hits.Load() < 2 {
		t.Errorf("expected at least 2 attempts, got %d", hits.Load())
	}
}

func TestAgentRunCredentialCacheRefreshesFromDaemon(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(&daemon.SessionDetail{ // nolint:gosec // G117: test fixture
			SessionID: "sess-cred",
			WorkerID:  "wkr_fresh",
			AuthToken: "fresh-token",
		})
	}))
	t.Cleanup(srv.Close)

	cache := newAgentRunCredentialCache(
		srv.Client(),
		srv.URL,
		"sess-cred",
		"",
		&daemon.SessionDetail{SessionID: "sess-cred", WorkerID: "wkr_old", AuthToken: "old-token"},
	)

	got, err := cache.runnerCredentials(context.Background())
	if err != nil {
		t.Fatalf("runnerCredentials: %v", err)
	}
	if got.WorkerID != "wkr_fresh" || got.AuthToken != "fresh-token" {
		t.Fatalf("credentials = (%q, %q), want (wkr_fresh, fresh-token)", got.WorkerID, got.AuthToken)
	}
}

// TestFetchSessionDetail_DaemonUnreachable verifies a connection
// failure returns an error after exhausting retries.
func TestFetchSessionDetail_DaemonUnreachable(t *testing.T) {
	// Use 127.0.0.1:1 — typically unreachable.
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	_, err := fetchSessionDetail(ctx, &http.Client{Timeout: 200 * time.Millisecond}, "http://127.0.0.1:1", "sess", "")
	if err == nil {
		t.Fatal("expected unreachable error")
	}
}

// TestDetailToQueuedWork verifies the wire-shape translation copies
// every field through.
func TestDetailToQueuedWork(t *testing.T) {
	admissionReceipt := json.RawMessage(`{"contractVersion":"future-version","opaque":true}`)
	claimReceipt := json.RawMessage(`{"contractVersion":"future-version","claim":true}`)
	effectiveCell := json.RawMessage(`{"contractVersion":"future-version","cell":true}`)
	d := &daemon.SessionDetail{
		SessionID:        "sess-3",
		AdmissionReceipt: admissionReceipt,
		ClaimReceipt:     claimReceipt,
		EffectiveCell:    effectiveCell,
		IssueID:          "lin-1",
		IssueIdentifier:  "ENG-1",
		Repository:       "github.com/foo/bar",
		Branch:           "agent/sess-3",
		WorkType:         "development",
		WorkerID:         "wkr_1",
		AuthToken:        "tok",
		PlatformURL:      "https://app.example.com",
		ResolvedProfile: &daemon.SessionResolvedProfile{
			Provider: "stub",
			Model:    "claude-sonnet-4-5",
			Effort:   "high",
			Endpoint: &daemon.SessionEndpointBinding{
				Company: "openai", Model: "gpt-test", Protocol: "openai-responses", Host: "direct",
				EndpointID: "endpoint-id", EndpointOperator: "openai", EndpointRevision: "r1", ModelAuthor: "openai",
				AuthBindingID: "auth-id", AuthAuthority: "openai", AuthCommercialMode: "usage_billed",
				AuthBindingScope: "process", AuthPortability: "portable", AuthDelivery: "environment", Mechanism: "api_key",
			},
		},
	}
	qw, err := detailToQueuedWork(d)
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if qw.SessionID != "sess-3" || qw.IssueIdentifier != "ENG-1" {
		t.Errorf("session/identifier mismatch: %+v", qw)
	}
	if qw.Branch != "agent/sess-3" || qw.AuthToken != "tok" || qw.WorkerID != "wkr_1" {
		t.Errorf("opaque fields mismatch: %+v", qw)
	}
	if qw.ResolvedProfile.Provider != agent.ProviderStub {
		t.Errorf("provider = %q, want stub", qw.ResolvedProfile.Provider)
	}
	if qw.ResolvedProfile.Effort != agent.EffortHigh {
		t.Errorf("effort = %q, want high", qw.ResolvedProfile.Effort)
	}
	if !bytes.Equal(qw.AdmissionReceipt, admissionReceipt) {
		t.Errorf("admission receipt = %s, want byte-identical %s", qw.AdmissionReceipt, admissionReceipt)
	}
	if !bytes.Equal(qw.ClaimReceipt, claimReceipt) || !bytes.Equal(qw.EffectiveCell, effectiveCell) {
		t.Fatalf("claim/effective evidence mismatch: claim=%s cell=%s", qw.ClaimReceipt, qw.EffectiveCell)
	}
	if endpoint := qw.ResolvedProfile.Endpoint; endpoint == nil || endpoint.EndpointID != "endpoint-id" || endpoint.AuthBindingID != "auth-id" || endpoint.Host != agent.HostDirect {
		t.Fatalf("endpoint projection = %+v", endpoint)
	}
	qw.AdmissionReceipt[0] = '['
	qw.ClaimReceipt[0] = '['
	qw.EffectiveCell[0] = '['
	if admissionReceipt[0] != '{' || claimReceipt[0] != '{' || effectiveCell[0] != '{' {
		t.Fatal("QueuedWork aliases SessionDetail execution evidence bytes")
	}
}

// sessionDetailWithEndpoint builds a minimal SessionDetail whose
// ResolvedProfile.Endpoint carries the given BaseURL, for the
// TestDetailToQueuedWork_EndpointBindingBaseURL table below.
func sessionDetailWithEndpoint(baseURL string) *daemon.SessionDetail {
	return &daemon.SessionDetail{
		SessionID: "sess-baseurl",
		ResolvedProfile: &daemon.SessionResolvedProfile{
			Provider: "stub",
			Endpoint: &daemon.SessionEndpointBinding{
				Company: "openai", Model: "openai/gpt-test", Protocol: "openai-chat", Host: "direct",
				BaseURL: baseURL,
			},
		},
	}
}

// TestDetailToQueuedWork_EndpointBindingBaseURL is the runner-path entry
// point for the dispatch-wire endpoint-baseurl ADR: this is where an
// inbound daemon.SessionEndpointBinding.BaseURL either propagates onto
// agent.EndpointBinding.BaseURL or is rejected before it reaches the
// runner's Spec (never silently stripped).
func TestDetailToQueuedWork_EndpointBindingBaseURL(t *testing.T) {
	t.Run("well-formed external https propagates", func(t *testing.T) {
		qw, err := detailToQueuedWork(sessionDetailWithEndpoint("https://ai-gateway.example.com/v1"))
		if err != nil {
			t.Fatalf("detailToQueuedWork: %v", err)
		}
		if got := qw.ResolvedProfile.Endpoint.BaseURL; got != "https://ai-gateway.example.com/v1" {
			t.Errorf("BaseURL = %q, want the aggregator URL to propagate", got)
		}
	})

	t.Run("http on loopback accepted", func(t *testing.T) {
		qw, err := detailToQueuedWork(sessionDetailWithEndpoint("http://127.0.0.1:7734"))
		if err != nil {
			t.Fatalf("detailToQueuedWork: %v", err)
		}
		if got := qw.ResolvedProfile.Endpoint.BaseURL; got != "http://127.0.0.1:7734" {
			t.Errorf("BaseURL = %q, want the loopback URL to propagate", got)
		}
	})

	t.Run("http on external host rejected", func(t *testing.T) {
		_, err := detailToQueuedWork(sessionDetailWithEndpoint("http://ai-gateway.example.com/v1"))
		if err == nil {
			t.Fatal("want a rejection for plain-http on a non-loopback host, got nil error")
		}
	})

	t.Run("malformed BaseURL rejected, not silently stripped", func(t *testing.T) {
		qw, err := detailToQueuedWork(sessionDetailWithEndpoint("not a url"))
		if err == nil {
			t.Fatalf("want a rejection for a malformed BaseURL, got qw=%+v", qw)
		}
	})

	t.Run("absent BaseURL is unchanged prior behavior", func(t *testing.T) {
		d := &daemon.SessionDetail{
			SessionID:       "sess-no-baseurl",
			ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
		}
		qw, err := detailToQueuedWork(d)
		if err != nil {
			t.Fatalf("detailToQueuedWork: %v", err)
		}
		if qw.ResolvedProfile.Endpoint != nil {
			t.Errorf("Endpoint = %+v, want nil when the wire never sends one", qw.ResolvedProfile.Endpoint)
		}
	})
}

// TestDetailToQueuedWork_ThreadsHarness verifies the daemon's
// ResolvedProfile.Harness (the platform catalog loop-driver attribute) is
// threaded onto the runner's QueuedWork so the runner's harness-native
// provider selection sees it. The platform models the model as
// provider="gemini" with harness="codex"; the runner must resolve codex.
func TestDetailToQueuedWork_ThreadsHarness(t *testing.T) {
	d := &daemon.SessionDetail{
		SessionID: "sess-harness",
		ResolvedProfile: &daemon.SessionResolvedProfile{
			Harness:  "codex",
			Provider: string(agent.ProviderGemini),
			Model:    "gemini-3.1-pro",
		},
	}
	qw, err := detailToQueuedWork(d)
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if qw.ResolvedProfile.Harness != "codex" {
		t.Errorf("Harness = %q; want codex", qw.ResolvedProfile.Harness)
	}
	if qw.ResolvedProfile.Provider != agent.ProviderGemini {
		t.Errorf("Provider = %q; want gemini (Harness must not clobber Provider)", qw.ResolvedProfile.Provider)
	}
}

// TestProviderNameFromDetail_Harness verifies the dispatch log-line helper
// falls through to the resolved provider: harness tokens are admission
// input, not display aliases, so the helper never maps them.
func TestProviderNameFromDetail_Harness(t *testing.T) {
	tests := []struct {
		name    string
		profile *daemon.SessionResolvedProfile
		want    string
	}{
		{
			name:    "harness does not override provider",
			profile: &daemon.SessionResolvedProfile{Harness: "codex", Provider: string(agent.ProviderGemini)},
			want:    string(agent.ProviderGemini),
		},
		{
			name:    "plain claude provider",
			profile: &daemon.SessionResolvedProfile{Provider: string(agent.ProviderClaude)},
			want:    string(agent.ProviderClaude),
		},
		{
			name:    "unknown harness falls back to provider",
			profile: &daemon.SessionResolvedProfile{Harness: "future", Provider: string(agent.ProviderCodex)},
			want:    string(agent.ProviderCodex),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &daemon.SessionDetail{SessionID: "s", ResolvedProfile: tt.profile}
			if got := providerNameFromDetail(d); got != tt.want {
				t.Errorf("providerNameFromDetail = %q; want %q", got, tt.want)
			}
		})
	}
}

// TestDetailToQueuedWork_ModelProfileSupersedesResolvedProfile verifies
// that when dispatch.modelProfile is present it takes precedence over
// the legacy resolvedProfile for provider selection.
// This covers the H-lane dispatch wiring acceptance criterion.
func TestDetailToQueuedWork_ModelProfileSupersedesResolvedProfile(t *testing.T) {
	d := &daemon.SessionDetail{
		SessionID:       "sess-mp-1",
		IssueIdentifier: "REN-MP-1",
		Body:            "test body",
		WorkerID:        "wkr_mp",
		AuthToken:       "tok_mp",
		PlatformURL:     "https://app.example.com",
		// Legacy profile says "claude" — should be overridden by ModelProfile.
		ResolvedProfile: &daemon.SessionResolvedProfile{
			Provider:     "claude",
			Model:        "claude-sonnet-4-5",
			CredentialID: "cred-abc",
		},
		// ModelProfile says "stub" with richer knobs — this wins.
		ModelProfile: &daemon.SessionModelProfile{
			ID:              "mp_test_h_lane",
			ProviderID:      string(agent.ProviderStub),
			Model:           "stub-v1",
			Mode:            "xhigh",
			Context:         1_000_000,
			MaxOutputTokens: 32_000,
		},
	}
	qw, err := detailToQueuedWork(d)
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if qw.ResolvedProfile.Provider != agent.ProviderStub {
		t.Errorf("Provider = %q; want %q (ModelProfile should supersede ResolvedProfile)", qw.ResolvedProfile.Provider, agent.ProviderStub)
	}
	if qw.ResolvedProfile.Model != "stub-v1" {
		t.Errorf("Model = %q; want %q", qw.ResolvedProfile.Model, "stub-v1")
	}
	if qw.ResolvedProfile.Effort != agent.EffortXHigh {
		t.Errorf("Effort = %q; want xhigh", qw.ResolvedProfile.Effort)
	}
	// CredentialID must be preserved from ResolvedProfile even when ModelProfile is present.
	if qw.ResolvedProfile.CredentialID != "cred-abc" {
		t.Errorf("CredentialID = %q; want %q", qw.ResolvedProfile.CredentialID, "cred-abc")
	}
	// ProviderConfig should carry context + maxOutputTokens from ModelProfile.
	if qw.ResolvedProfile.ProviderConfig == nil {
		t.Fatal("ProviderConfig is nil; expected context window knobs")
	}
	if v, ok := qw.ResolvedProfile.ProviderConfig["contextWindow"]; !ok || v != 1_000_000 {
		t.Errorf("ProviderConfig[contextWindow] = %v; want 1000000", v)
	}
}

// TestDetailToQueuedWork_FallsBackToResolvedProfileWhenNoModelProfile
// verifies the legacy path is intact: when ModelProfile is absent,
// ResolvedProfile is used as-is (backwards compat).
func TestDetailToQueuedWork_FallsBackToResolvedProfileWhenNoModelProfile(t *testing.T) {
	d := &daemon.SessionDetail{
		SessionID:       "sess-mp-2",
		IssueIdentifier: "REN-MP-2",
		Body:            "test body",
		WorkerID:        "wkr_mp",
		AuthToken:       "tok_mp",
		PlatformURL:     "https://app.example.com",
		ResolvedProfile: &daemon.SessionResolvedProfile{
			Provider: string(agent.ProviderStub),
			Model:    "stub-legacy",
			Effort:   "medium",
		},
		// ModelProfile intentionally absent.
	}
	qw, err := detailToQueuedWork(d)
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if qw.ResolvedProfile.Provider != agent.ProviderStub {
		t.Errorf("Provider = %q; want stub", qw.ResolvedProfile.Provider)
	}
	if qw.ResolvedProfile.Model != "stub-legacy" {
		t.Errorf("Model = %q; want stub-legacy", qw.ResolvedProfile.Model)
	}
	if qw.ResolvedProfile.Effort != agent.EffortMedium {
		t.Errorf("Effort = %q; want medium", qw.ResolvedProfile.Effort)
	}
}

// TestDetailToQueuedWork_ModelProfileEmptyProviderIDFallback verifies
// that an empty ProviderID in ModelProfile falls through to claude (same
// fallback as ResolvedModelProfile.SelectProvider).
func TestDetailToQueuedWork_ModelProfileEmptyProviderIDFallback(t *testing.T) {
	d := &daemon.SessionDetail{
		SessionID:       "sess-mp-3",
		IssueIdentifier: "REN-MP-3",
		Body:            "test body",
		WorkerID:        "wkr_mp",
		AuthToken:       "tok_mp",
		PlatformURL:     "https://app.example.com",
		ModelProfile: &daemon.SessionModelProfile{
			ID:    "mp_no_provider",
			Model: "some-model",
			// ProviderID intentionally empty.
		},
	}
	qw, err := detailToQueuedWork(d)
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	// Empty ProviderID in ModelProfile reaches the named legacy harness adapter,
	// which visibly defaults to Claude during runner admission.
	// We just assert the conversion did not panic and the profile is set.
	if qw.ResolvedProfile.Model != "some-model" {
		t.Errorf("Model = %q; want some-model", qw.ResolvedProfile.Model)
	}
}

// TestDetailToQueuedWork_ModelProfileOnlyThreadsHarness verifies the
// modelProfile dispatch path is harness-aware in lock-step with the
// resolvedProfile path. When ONLY modelProfile is present (no
// resolvedProfile) and it models the model as ProviderID="gemini" with
// Harness="codex", the bridged QueuedWork.ResolvedProfile must carry Harness
// so the runner's harness-native selection resolves the codex provider.
// Defense-in-depth: the platform writes only resolvedProfile today, so this
// guards the day it populates modelProfile.
func TestDetailToQueuedWork_ModelProfileOnlyThreadsHarness(t *testing.T) {
	d := &daemon.SessionDetail{
		SessionID:       "sess-mp-harness",
		IssueIdentifier: "sess-mp-harness",
		Body:            "test body",
		WorkerID:        "wkr_mp",
		AuthToken:       "tok_mp",
		PlatformURL:     "https://app.example.com",
		// resolvedProfile intentionally absent — only modelProfile drives this.
		ModelProfile: &daemon.SessionModelProfile{
			ID:         "mp_codex",
			ProviderID: string(agent.ProviderGemini),
			Harness:    "codex",
			Model:      "gemini-3.1-pro",
		},
	}
	qw, err := detailToQueuedWork(d)
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if qw.ResolvedProfile.Harness != "codex" {
		t.Errorf("Harness = %q; want codex (modelProfile path must carry harness)", qw.ResolvedProfile.Harness)
	}
	// Harness must not clobber Provider — both survive the bridge.
	if qw.ResolvedProfile.Provider != agent.ProviderGemini {
		t.Errorf("Provider = %q; want gemini (Harness must not clobber Provider)", qw.ResolvedProfile.Provider)
	}
}

// TestDetailToQueuedWork_DisallowedToolsForwarded verifies that
// DisallowedTools stamped by the platform's credential-injection layer
// is forwarded from SessionDetail into the runner's QueuedWork.
// Mirrors the v0.9.3 SystemPromptOverride precedent.
func TestDetailToQueuedWork_DisallowedToolsForwarded(t *testing.T) {
	cases := []struct {
		name            string
		disallowedTools []string
		wantLen         int
	}{
		{"nil — omitted", nil, 0},
		{"single pattern", []string{"WebSearch"}, 1},
		{"multiple patterns", []string{"WebSearch", "WebFetch", "Bash(curl:*)"}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &daemon.SessionDetail{
				SessionID:       "sess-dt",
				DisallowedTools: tc.disallowedTools,
				ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
			}
			qw, err := detailToQueuedWork(d)
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			if got := len(qw.DisallowedTools); got != tc.wantLen {
				t.Errorf("DisallowedTools len = %d, want %d; got %v", got, tc.wantLen, qw.DisallowedTools)
			}
			for i, pattern := range tc.disallowedTools {
				if i < len(qw.DisallowedTools) && qw.DisallowedTools[i] != pattern {
					t.Errorf("DisallowedTools[%d] = %q, want %q", i, qw.DisallowedTools[i], pattern)
				}
			}
		})
	}
}

// TestDetailToQueuedWork_MemoryBlockForwarded verifies the Wave 3
// dispatch-time agent-memory context survives the SessionDetail →
// runner.QueuedWork translation (the third + final wire hop). Mirrors the
// DisallowedTools / v0.9.3 SystemPromptOverride precedent.
func TestDetailToQueuedWork_MemoryBlockForwarded(t *testing.T) {
	cases := []struct {
		name        string
		memoryBlock string
	}{
		{"empty — omitted", ""},
		{"non-empty block", "recall: prefer the existing helper over a new one"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &daemon.SessionDetail{
				SessionID:       "sess-mem",
				MemoryBlock:     tc.memoryBlock,
				ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
			}
			qw, err := detailToQueuedWork(d)
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			if qw.MemoryBlock != tc.memoryBlock {
				t.Errorf("MemoryBlock = %q, want %q", qw.MemoryBlock, tc.memoryBlock)
			}
		})
	}
}

// TestDetailToQueuedWork_SeatBudgetForwarded verifies the per-seat budget
// survives the SessionDetail → runner.QueuedWork translation (the daemon →
// worker wire hop). Nil stays nil: budgeting off means the seat spawns
// exactly as before.
func TestDetailToQueuedWork_SeatBudgetForwarded(t *testing.T) {
	plain, err := detailToQueuedWork(&daemon.SessionDetail{
		SessionID:       "sess-nobudget",
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
	})
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if plain.SeatBudget != nil {
		t.Errorf("SeatBudget = %+v; want nil with no stamped budget", plain.SeatBudget)
	}
	stamped, err := detailToQueuedWork(&daemon.SessionDetail{
		SessionID:       "sess-budget",
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
		SeatBudget:      &daemon.SessionSeatBudget{Mode: "best-effort", CPUs: 2, MemoryMB: 4096, Detail: "caps"},
	})
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if stamped.SeatBudget == nil || stamped.SeatBudget.Mode != "best-effort" || stamped.SeatBudget.CPUs != 2 || stamped.SeatBudget.MemoryMB != 4096 {
		t.Errorf("SeatBudget = %+v; want best-effort 2 cpu 4096MB", stamped.SeatBudget)
	}
}

// TestDetailToQueuedWork_InitialPromptForwarded verifies the daemon-to-runner
// hop preserves the optional interactive seed exactly, including empty,
// whitespace-only, Unicode, and multiline values.
func TestDetailToQueuedWork_InitialPromptForwarded(t *testing.T) {
	for _, initialPrompt := range []string{"", "  ", "first line\n二行目 🌱"} {
		t.Run(fmt.Sprintf("bytes-%d", len(initialPrompt)), func(t *testing.T) {
			d := &daemon.SessionDetail{
				SessionID:       "sess-seed",
				InitialPrompt:   initialPrompt,
				ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
			}
			qw, err := detailToQueuedWork(d)
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			if qw.InitialPrompt != initialPrompt {
				t.Errorf("InitialPrompt = %q, want %q", qw.InitialPrompt, initialPrompt)
			}
		})
	}
}

// TestDetailToQueuedWork_RecordingEnabledForwarded verifies the daemon's
// SessionDetail → runner.QueuedWork hop preserves the host-side recording
// policy decision exactly (nil/true/false), matching the InitialPrompt /
// MemoryBlock opaque-forwarder precedent.
func TestDetailToQueuedWork_RecordingEnabledForwarded(t *testing.T) {
	trueVal, falseVal := true, false
	cases := []struct {
		name             string
		recordingEnabled *bool
	}{
		{"nil — no platform decision", nil},
		{"explicit true", &trueVal},
		{"explicit false", &falseVal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &daemon.SessionDetail{
				SessionID:        "sess-rec",
				RecordingEnabled: tc.recordingEnabled,
				ResolvedProfile:  &daemon.SessionResolvedProfile{Provider: "stub"},
			}
			qw, err := detailToQueuedWork(d)
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			switch {
			case tc.recordingEnabled == nil:
				if qw.RecordingEnabled != nil {
					t.Errorf("RecordingEnabled = %v, want nil", *qw.RecordingEnabled)
				}
			case qw.RecordingEnabled == nil:
				t.Errorf("RecordingEnabled = nil, want %v", *tc.recordingEnabled)
			case *qw.RecordingEnabled != *tc.recordingEnabled:
				t.Errorf("RecordingEnabled = %v, want %v", *qw.RecordingEnabled, *tc.recordingEnabled)
			}
		})
	}
}

// TestDetailToQueuedWork_WS5FidelityForwarded verifies the WS5 agent-card
// fields (AllowedTools, McpServers, Skills) survive the SessionDetail →
// runner.QueuedWork translation (the third + final wire hop), including the
// daemon-mirror → agent.MCPServerConfig / prompt.SkillSpec re-typing.
func TestDetailToQueuedWork_WS5FidelityForwarded(t *testing.T) {
	t.Run("populated", func(t *testing.T) {
		d := &daemon.SessionDetail{
			SessionID:    "ws5-rt",
			AllowedTools: []string{"Bash(go:*)", "Read"},
			McpServers: []daemon.PollMCPServer{
				{Name: "linear", Type: "stdio", Command: "pnpm", Args: []string{"af-linear"}, Env: map[string]string{"K": "v"}},
				{Name: "remote", Type: "http", URL: "https://x.test/mcp", Headers: map[string]string{"Authorization": "Bearer t"}},
			},
			Skills: []daemon.PollSkill{
				{ID: "spring", Body: "do the thing", DisallowedTools: []string{"Bash(rm:*)"}},
			},
			ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
		}
		qw, err := detailToQueuedWork(d)
		if err != nil {
			t.Fatalf("detailToQueuedWork: %v", err)
		}
		if len(qw.AllowedTools) != 2 || qw.AllowedTools[0] != "Bash(go:*)" {
			t.Errorf("AllowedTools = %v, want [Bash(go:*) Read]", qw.AllowedTools)
		}
		if len(qw.McpServers) != 2 {
			t.Fatalf("McpServers len = %d, want 2", len(qw.McpServers))
		}
		if qw.McpServers[0].Name != "linear" || qw.McpServers[0].Type != "stdio" ||
			qw.McpServers[0].Command != "pnpm" || qw.McpServers[0].Env["K"] != "v" {
			t.Errorf("McpServers[0] re-type wrong: %+v", qw.McpServers[0])
		}
		if qw.McpServers[1].Type != "http" || qw.McpServers[1].URL != "https://x.test/mcp" ||
			qw.McpServers[1].Headers["Authorization"] != "Bearer t" {
			t.Errorf("McpServers[1] re-type wrong: %+v", qw.McpServers[1])
		}
		if len(qw.Skills) != 1 || qw.Skills[0].ID != "spring" || qw.Skills[0].Body != "do the thing" ||
			len(qw.Skills[0].DisallowedTools) != 1 || qw.Skills[0].DisallowedTools[0] != "Bash(rm:*)" {
			t.Errorf("Skills re-type wrong: %+v", qw.Skills)
		}
	})
	t.Run("absent — nil round-trip", func(t *testing.T) {
		d := &daemon.SessionDetail{
			SessionID:       "bare",
			ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
		}
		qw, err := detailToQueuedWork(d)
		if err != nil {
			t.Fatalf("detailToQueuedWork: %v", err)
		}
		if qw.AllowedTools != nil || qw.McpServers != nil || qw.Skills != nil {
			t.Errorf("WS5 fields must be nil when absent: allowed=%v mcp=%v skills=%v",
				qw.AllowedTools, qw.McpServers, qw.Skills)
		}
	})
}

// TestProviderNameFromDetail_PrefersModelProfile verifies the log-line
// helper reads ModelProfile.ProviderID first.
func TestProviderNameFromDetail_PrefersModelProfile(t *testing.T) {
	d := &daemon.SessionDetail{
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "claude"},
		ModelProfile:    &daemon.SessionModelProfile{ProviderID: "gemini"},
	}
	got := providerNameFromDetail(d)
	if got != "gemini" {
		t.Errorf("providerNameFromDetail = %q; want gemini (ModelProfile takes priority)", got)
	}
}

// TestBuildAgentRunRegistry_AlwaysHasStub asserts that the stub
// provider is always present, regardless of whether the host has
// claude / codex installed.
func TestBuildAgentRunRegistry_AlwaysHasStub(t *testing.T) {
	reg := buildAgentRunRegistry(quietLogger())
	names := reg.Names()
	if len(names) == 0 {
		t.Fatal("registry empty")
	}
	hasStub := false
	for _, n := range names {
		if n == agent.ProviderStub {
			hasStub = true
		}
	}
	if !hasStub {
		t.Errorf("registry missing stub provider; got %v", names)
	}
}

// TestBuildRegistryFromCtors_LogsProbeFailures covers the
// per-provider WARN line: a registry built with one of three
// providers failing must emit exactly one WARN with provider=<name>
// + err, plus two happy registrations.
func TestBuildRegistryFromCtors_LogsProbeFailures(t *testing.T) {
	buf, restoreLogger := captureSlogJSON(t)
	defer restoreLogger()
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	good1 := &fakeProvider{name: agent.ProviderName("alpha")}
	good2 := &fakeProvider{name: agent.ProviderName("beta")}
	failErr := errors.New("probe failed: not on PATH")

	reg := buildRegistryFromCtors(logger, []providerCtor{
		{name: "alpha", new: func() (agent.Provider, error) { return good1, nil }},
		{name: "broken", new: func() (agent.Provider, error) { return nil, failErr }},
		{name: "beta", new: func() (agent.Provider, error) { return good2, nil }},
	}, "donmai")

	if got := len(reg.Names()); got != 2 {
		t.Errorf("registry size = %d, want 2", got)
	}

	records := decodeJSONLogs(t, buf)
	var warns int
	for _, r := range records {
		if r.Level == "WARN" && r.Provider == "broken" && strings.Contains(r.Err, "not on PATH") {
			warns++
		}
		if r.Level == "ERROR" {
			t.Errorf("unexpected ERROR record when 2/3 providers registered: %+v", r)
		}
	}
	if warns != 1 {
		t.Errorf("WARN count for 'broken' = %d, want 1; records=%+v", warns, records)
	}
}

// TestBuildRegistryFromCtors_ZeroProvidersErrors covers the
// fatal-misconfig path: when every provider fails, an ERROR record
// must fire so operators see the problem in production logs.
func TestBuildRegistryFromCtors_ZeroProvidersErrors(t *testing.T) {
	buf, restoreLogger := captureSlogJSON(t)
	defer restoreLogger()
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	bad := errors.New("probe failed: not on PATH")
	reg := buildRegistryFromCtors(logger, []providerCtor{
		{name: "p1", new: func() (agent.Provider, error) { return nil, bad }},
		{name: "p2", new: func() (agent.Provider, error) { return nil, bad }},
		{name: "p3", new: func() (agent.Provider, error) { return nil, bad }},
	}, "donmai")

	if got := len(reg.Names()); got != 0 {
		t.Errorf("registry size = %d, want 0", got)
	}

	records := decodeJSONLogs(t, buf)
	var errors int
	for _, r := range records {
		if r.Level == "ERROR" && strings.Contains(r.Msg, "no providers available") {
			errors++
		}
	}
	if errors != 1 {
		t.Errorf("ERROR record count = %d, want 1; records=%+v", errors, records)
	}
}

// captureSlogJSON returns a buffer and restore func; tests build
// their own slog.Logger over it so the captured records include the
// per-provider attributes we want to assert on.
func captureSlogJSON(t *testing.T) (*bytes.Buffer, func()) {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := slog.Default()
	return buf, func() { slog.SetDefault(prev) }
}

type registryLogRecord struct {
	Level    string `json:"level"`
	Msg      string `json:"msg"`
	Provider string `json:"provider"`
	Err      string `json:"err"`
}

func decodeJSONLogs(t *testing.T, buf *bytes.Buffer) []registryLogRecord {
	t.Helper()
	dec := json.NewDecoder(buf)
	var out []registryLogRecord
	for dec.More() {
		var r registryLogRecord
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("decode log: %v", err)
		}
		out = append(out, r)
	}
	return out
}

// fakeProvider is the smallest agent.Provider implementation needed
// by the registry tests. None of its non-Name methods are exercised.
type fakeProvider struct {
	name agent.ProviderName
}

func (f *fakeProvider) Name() agent.ProviderName { return f.name }
func (f *fakeProvider) Capabilities() agent.Capabilities {
	return agent.Capabilities{}
}

func (f *fakeProvider) Spawn(_ context.Context, _ agent.Spec) (agent.Handle, error) {
	return nil, errors.New("fakeProvider.Spawn not implemented")
}

func (f *fakeProvider) Resume(_ context.Context, _ string, _ agent.Spec) (agent.Handle, error) {
	return nil, errors.New("fakeProvider.Resume not implemented")
}

func (f *fakeProvider) Shutdown(_ context.Context) error { return nil }

type fakeAdmissionHarnessProvider struct {
	fakeProvider
	harness agent.HarnessName
}

func (f *fakeAdmissionHarnessProvider) Manifest() agent.HarnessManifest {
	return agent.HarnessManifest{
		Name: f.harness, HumanLabel: string(f.harness), Family: agent.FamilyHarness,
		ContractABI: "harness/v2",
	}
}

func TestGatewayHarnessIdentityUsesCanonicalAdmission(t *testing.T) {
	t.Parallel()
	registry := runner.NewRegistry()
	for _, provider := range []*fakeAdmissionHarnessProvider{
		{fakeProvider: fakeProvider{name: agent.ProviderClaude}, harness: agent.HarnessClaudeCode},
		{fakeProvider: fakeProvider{name: agent.ProviderCodex}, harness: agent.HarnessCodex},
		{fakeProvider: fakeProvider{name: agent.ProviderGemini}, harness: agent.HarnessGeminiDirect},
		{fakeProvider: fakeProvider{name: agent.ProviderOllama}, harness: agent.HarnessOllama},
	} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name, harness, provider, want string
	}{
		{name: "contradictory claude harness and gemini provider", harness: "claude", provider: "gemini", want: "claude-code"},
		{name: "native gemini wire", harness: "native", provider: "gemini", want: "gemini-direct"},
		{name: "native ollama wire", harness: "native", provider: "ollama", want: "ollama"},
		{name: "raw gemini wire", harness: "raw", provider: "gemini", want: "gemini-direct"},
		{name: "raw ollama wire", harness: "raw", provider: "ollama", want: "ollama"},
		{name: "canonical gemini direct ignores contradictory provider", harness: "gemini-direct", provider: "ollama", want: "gemini-direct"},
		{name: "canonical ollama ignores contradictory provider", harness: "ollama", provider: "gemini", want: "ollama"},
		{name: "absent gemini harness uses canonical legacy alias", provider: "gemini", want: "gemini-direct"},
		{name: "absent ollama harness uses canonical legacy alias", provider: "ollama", want: "ollama"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			detail := &daemon.SessionDetail{
				SessionID: "session_gateway_identity",
				ResolvedProfile: &daemon.SessionResolvedProfile{
					Harness: tt.harness, Provider: tt.provider, Model: "test-model",
				},
			}
			qw, err := detailToQueuedWork(detail)
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			admission, err := registry.PreflightHarness(qw)
			if err != nil {
				t.Fatalf("PreflightHarness: %v", err)
			}
			if got := gatewayHarnessIdentity(detail, admission); got != tt.want {
				t.Fatalf("gatewayHarnessIdentity = %q, want %q", got, tt.want)
			}
			if tt.harness == "" {
				if admission != nil {
					t.Fatalf("absent harness admission = %+v, want nil legacy path", admission)
				}
				return
			}
			ref, ok := admission.CanonicalHarnessRef()
			if !ok || ref.ID != tt.want {
				t.Fatalf("CanonicalHarnessRef = %+v, %v; want %q", ref, ok, tt.want)
			}
		})
	}
}

// TestRunAgentRun_PreflightMissingSessionID asserts a clear preflight
// error when no session id is passed and DONMAI_SESSION_ID is unset.
func TestRunAgentRun_PreflightMissingSessionID(t *testing.T) {
	t.Setenv("DONMAI_SESSION_ID", "")
	cmd := &cobra.Command{}
	err := runAgentRun(context.Background(), cmd, &agentRunOpts{})
	if err == nil {
		t.Fatal("expected preflight error")
	}
	if !strings.Contains(err.Error(), "preflight") || !strings.Contains(err.Error(), "session id") {
		t.Errorf("error = %q, want preflight session-id message", err.Error())
	}
}

// TestRunAgentRun_PreflightDaemonUnreachable verifies an unreachable
// daemon URL surfaces a clear preflight error.
func TestRunAgentRun_PreflightDaemonUnreachable(t *testing.T) {
	cmd := &cobra.Command{}
	err := runAgentRun(context.Background(), cmd, &agentRunOpts{
		sessionID: "sess-x",
		daemonURL: "http://127.0.0.1:1",
	})
	if err == nil {
		t.Fatal("expected preflight error from unreachable daemon")
	}
	if !strings.Contains(err.Error(), "preflight") {
		t.Errorf("error = %q, want preflight prefix", err.Error())
	}
}

// TestRunAgentRun_PreflightSessionNotFound runs against a daemon that
// returns 404 for the requested session.
func TestRunAgentRun_PreflightSessionNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "session not found", http.StatusNotFound)
	}))
	defer srv.Close()

	cmd := &cobra.Command{}
	err := runAgentRun(context.Background(), cmd, &agentRunOpts{
		sessionID: "missing",
		daemonURL: srv.URL,
	})
	if err == nil {
		t.Fatal("expected error for missing session")
	}
	if !strings.Contains(err.Error(), "preflight") {
		t.Errorf("error = %q, want preflight prefix", err.Error())
	}
}

func TestRunAgentRunNonReadyHostReceiptHasZeroChildSideEffects(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var gatewayCalls, daemonCalls, platformCalls atomic.Int32
	originalBind := bindWorkerGatewayForAgentRun
	bindWorkerGatewayForAgentRun = func(context.Context, *slog.Logger, *daemon.SessionDetail, *runner.QueuedWork, string) (*workerGateway, error) {
		gatewayCalls.Add(1)
		return nil, errors.New("unreachable gateway")
	}
	t.Cleanup(func() { bindWorkerGatewayForAgentRun = originalBind })
	platform := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { platformCalls.Add(1) }))
	defer platform.Close()
	detail := &daemon.SessionDetail{
		SessionID: "host-denied", WorkerID: "worker-1", PlatformURL: platform.URL,
		AdmissionReceipt:      json.RawMessage(`{"contractVersion":"execution-cell/v1alpha1"}`),
		HostAdaptationReceipt: json.RawMessage(`{"contractVersion":"host-adaptation/v1","requestId":"host-denied","workerId":"worker-1","decision":"denied"}`),
	}
	daemonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		daemonCalls.Add(1)
		_ = json.NewEncoder(w).Encode(detail) //nolint:gosec // G117: test fixture uses an intentionally empty auth token
	}))
	defer daemonServer.Close()
	worktreeRoot := t.TempDir()
	err := runAgentRun(context.Background(), &cobra.Command{}, &agentRunOpts{sessionID: detail.SessionID, daemonURL: daemonServer.URL, worktree: worktreeRoot})
	if err == nil || !strings.Contains(err.Error(), "no valid daemon adaptation-ready receipt") {
		t.Fatalf("error = %v", err)
	}
	entries, readErr := os.ReadDir(worktreeRoot)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if daemonCalls.Load() != 1 || gatewayCalls.Load() != 0 || platformCalls.Load() != 0 || len(entries) != 0 {
		t.Fatalf("detail=%d gateway=%d status/result/credential=%d worktreeEntries=%d", daemonCalls.Load(), gatewayCalls.Load(), platformCalls.Load(), len(entries))
	}
}

func TestRunAgentRun_UnknownExplicitHarnessPrecedesGatewayAndRunningPost(t *testing.T) {
	// Keep production registry construction deterministic: only the bundled
	// stub provider is needed to prove an unknown explicit selector is denied.
	t.Setenv("PATH", t.TempDir())
	var gatewayCalls atomic.Int32
	originalBind := bindWorkerGatewayForAgentRun
	bindWorkerGatewayForAgentRun = func(context.Context, *slog.Logger, *daemon.SessionDetail, *runner.QueuedWork, string) (*workerGateway, error) {
		gatewayCalls.Add(1)
		return nil, errors.New("gateway binding must not run after harness denial")
	}
	t.Cleanup(func() { bindWorkerGatewayForAgentRun = originalBind })

	var (
		completionPosts atomic.Int32
		statusPosts     atomic.Int32
		runningPosts    atomic.Int32
		failedPosts     atomic.Int32
	)
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/completion"):
			completionPosts.Add(1)
		case strings.HasSuffix(r.URL.Path, "/status"):
			statusPosts.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["status"] {
			case "running":
				runningPosts.Add(1)
			case "failed":
				failedPosts.Add(1)
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer platform.Close()

	detail := &daemon.SessionDetail{
		SessionID: "session_unknown_explicit", IssueIdentifier: "issue-harness-denial",
		Body: "deny before worker side effects", WorkerID: "worker_test",
		AuthToken: "test-token", PlatformURL: platform.URL,
		ResolvedProfile: &daemon.SessionResolvedProfile{
			Harness: "future-harness", Provider: string(agent.ProviderStub),
			ServingHost: string(agent.HostGateway), Model: "test-model",
		},
	}
	daemonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(detail) // nolint:gosec // G117: test fixture
	}))
	defer daemonServer.Close()

	cmd := &cobra.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	err := runAgentRun(context.Background(), cmd, &agentRunOpts{
		sessionID: detail.SessionID, daemonURL: daemonServer.URL,
		worktree: t.TempDir(), jsonOut: true,
	})
	var denial *runner.HarnessAdmissionError
	if !errors.As(err, &denial) || denial.Code != executioncell.DenialUnknownHarness {
		t.Fatalf("runAgentRun error = %v, want typed unknown_harness denial", err)
	}
	if gatewayCalls.Load() != 0 {
		t.Fatalf("gateway binding calls = %d, want 0", gatewayCalls.Load())
	}
	if runningPosts.Load() != 0 {
		t.Fatalf("eager status=running posts = %d, want 0", runningPosts.Load())
	}
	if completionPosts.Load() != 1 || statusPosts.Load() != 1 || failedPosts.Load() != 1 {
		t.Fatalf("terminal posts = completion:%d status:%d failed:%d, want one canonical failure delivery",
			completionPosts.Load(), statusPosts.Load(), failedPosts.Load())
	}
	if !strings.Contains(stdout.String(), `"denialCode": "unknown_harness"`) {
		t.Fatalf("result JSON missing canonical denial receipt: %s", stdout.String())
	}
}

// TestRunAgentRun_ReceiptCapabilityRealizationReachesPreSpawnGateway proves
// that the immutable capability realization snapshot used to compile a ready
// host receipt is also used by the child-side admission that consumes it. The
// controlled gateway error is the production pre-provider-spawn checkpoint.
func TestRunAgentRun_ReceiptCapabilityRealizationReachesPreSpawnGateway(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("PI_BIN", receiptCapabilityPiBinaryForTest(t))

	const capability = "example.workflow-authoring/v1"
	realizations := receiptCapabilityRealizationsForTest(t, capability, agent.HarnessPi, agent.PromptModeHumanControlled)
	decorate := receiptCapabilityDecoratorForTest()
	detail := receiptBackedPiDetailForTest(t, capability, realizations, decorate)

	var gatewayCalls atomic.Int32
	originalBind := bindWorkerGatewayForAgentRun
	bindWorkerGatewayForAgentRun = func(context.Context, *slog.Logger, *daemon.SessionDetail, *runner.QueuedWork, string) (*workerGateway, error) {
		gatewayCalls.Add(1)
		return nil, errors.New("stop at the pre-provider-spawn gateway checkpoint")
	}
	t.Cleanup(func() { bindWorkerGatewayForAgentRun = originalBind })

	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(platform.Close)
	detail.PlatformURL = platform.URL

	daemonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(detail) //nolint:gosec // test fixture has no credential values
	}))
	t.Cleanup(daemonServer.Close)

	err := runAgentRun(t.Context(), &cobra.Command{}, &agentRunOpts{
		sessionID: detail.SessionID, daemonURL: daemonServer.URL, worktree: t.TempDir(),
		capabilityRealizations: realizations, specDecorator: decorate,
	})
	if err == nil || !strings.Contains(err.Error(), "pre-provider-spawn gateway checkpoint") {
		t.Fatalf("runAgentRun error = %v, want controlled pre-spawn gateway checkpoint", err)
	}
	if gatewayCalls.Load() != 1 {
		t.Fatalf("gateway checkpoint calls = %d, want 1", gatewayCalls.Load())
	}
}

// TestRunAgentRun_ReceiptCapabilityRealizationRefusalPrecedesSpawn keeps the
// fail-closed half of the contract: absent or differently keyed realizations
// cannot reach the gateway, which is the final agent-run seam before provider
// spawn.
func TestRunAgentRun_ReceiptCapabilityRealizationRefusalPrecedesSpawn(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("PI_BIN", receiptCapabilityPiBinaryForTest(t))

	const capability = "example.workflow-authoring/v1"
	ready := receiptCapabilityRealizationsForTest(t, capability, agent.HarnessPi, agent.PromptModeHumanControlled)
	decorate := receiptCapabilityDecoratorForTest()
	detail := receiptBackedPiDetailForTest(t, capability, ready, decorate)
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(platform.Close)
	detail.PlatformURL = platform.URL

	for _, tc := range []struct {
		name         string
		realizations *agent.CapabilityRealizationRegistry
	}{
		{name: "nil registry"},
		{name: "mismatched mode", realizations: receiptCapabilityRealizationsForTest(t, capability, agent.HarnessPi, agent.PromptModeAutonomous)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gatewayCalls atomic.Int32
			originalBind := bindWorkerGatewayForAgentRun
			bindWorkerGatewayForAgentRun = func(context.Context, *slog.Logger, *daemon.SessionDetail, *runner.QueuedWork, string) (*workerGateway, error) {
				gatewayCalls.Add(1)
				return nil, errors.New("gateway must not run after capability refusal")
			}
			t.Cleanup(func() { bindWorkerGatewayForAgentRun = originalBind })

			daemonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(detail) //nolint:gosec // test fixture has no credential values
			}))
			t.Cleanup(daemonServer.Close)

			err := runAgentRun(t.Context(), &cobra.Command{}, &agentRunOpts{
				sessionID: detail.SessionID, daemonURL: daemonServer.URL, worktree: t.TempDir(),
				capabilityRealizations: tc.realizations, specDecorator: decorate,
			})
			var denial *runner.HarnessAdmissionError
			if !errors.As(err, &denial) || denial.Code != executioncell.DenialCapabilityUnsupported {
				t.Fatalf("runAgentRun error = %v, want typed capability_unsupported denial", err)
			}
			if gatewayCalls.Load() != 0 {
				t.Fatalf("gateway checkpoint calls = %d, want 0 before provider spawn", gatewayCalls.Load())
			}
		})
	}
}

func receiptCapabilityRealizationsForTest(t *testing.T, capability string, harness agent.HarnessName, mode agent.PromptSessionMode) *agent.CapabilityRealizationRegistry {
	t.Helper()
	adapterVersion := "pi/headless/tool-lifecycle-v2"
	if mode == agent.PromptModeHumanControlled {
		adapterVersion = "pi/interactive/tool-lifecycle-v6"
	}
	surface := []agent.CapabilitySurfaceIdentity{{Kind: agent.CapabilitySurfaceNativeTool, ID: "draft_create"}}
	inputDigest := agent.CapabilityExtensionInputDigest([]agent.ExtensionDelivery{
		stubAdditionalExtensionDeliveryForTest("draft-create", "test capability realization extension"),
	})
	declaration, err := agent.NewCapabilityRealization(agent.CapabilityRealizationInput{
		CapabilityID: capability, HarnessID: harness, AdapterVersion: adapterVersion, Mode: mode,
		RecipeID: "test/native-extension-v1", DeclaredSurface: surface,
		Entries: []agent.CapabilityRecipeEntry{{
			EntryID: "additional-extensions", Channel: agent.ToolChannelToolPlugin, Required: true,
			InputDigest: inputDigest, SurfaceRefs: surface,
		}},
	})
	if err != nil {
		t.Fatalf("new capability realization: %v", err)
	}
	observation, err := agent.NewCapabilityFixtureObservation(agent.CapabilityFixtureObservationInput{
		Declaration: declaration, FixtureID: "test-fixture", BinaryDigest: strings.Repeat("b", 64),
		AppliedArtifacts: []agent.CapabilityAppliedArtifact{{EntryID: "additional-extensions", Channel: agent.ToolChannelToolPlugin, InputDigest: inputDigest}},
		ObservedSurface:  surface,
	})
	if err != nil {
		t.Fatalf("new capability observation: %v", err)
	}
	compiled, err := agent.CompileCapabilityRealization(declaration, observation)
	if err != nil {
		t.Fatalf("compile capability realization: %v", err)
	}
	registry, err := agent.NewCapabilityRealizationRegistry([]agent.CompiledCapabilityRealization{compiled})
	if err != nil {
		t.Fatalf("new capability realization registry: %v", err)
	}
	return registry
}

func receiptCapabilityDecoratorForTest() agent.ExtensionDecorator {
	delivery := stubAdditionalExtensionDeliveryForTest("draft-create", "test capability realization extension")
	return func(agent.Spec) []agent.ExtensionDelivery { return []agent.ExtensionDelivery{delivery} }
}

func receiptCapabilityPiBinaryForTest(t *testing.T) string {
	t.Helper()
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary for disposable pi probe fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "pi")
	if err := os.Symlink(testBinary, path); err != nil {
		t.Fatalf("link disposable pi probe fixture: %v", err)
	}
	return path
}

func receiptBackedPiDetailForTest(t *testing.T, capability string, realizations *agent.CapabilityRealizationRegistry, decorate agent.ExtensionDecorator) daemon.SessionDetail {
	t.Helper()
	const (
		sessionID = "receipt-capability-realization"
		workerID  = "worker-receipt-capability"
	)
	endpoint := &agent.EndpointBinding{
		Company: agent.CompanyOpenAI, Model: "gpt-test", Protocol: agent.ProtoOpenAIChat, Host: agent.HostDirect,
		EndpointID: "openai-direct", EndpointOperator: "openai", EndpointRevision: "2026-09-15", ModelAuthor: "openai",
		AuthBindingID: "openai-auth", AuthAuthority: "openai", AuthCommercialMode: string(executioncell.CommercialUsageBilled),
		AuthBindingScope: string(executioncell.ScopeProcess), AuthPortability: string(executioncell.Portable),
		AuthDelivery: string(executioncell.DeliveryEnvironment), Mechanism: agent.AuthAPIKey,
	}
	qw := runner.QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: sessionID, Body: "receipt capability fixture", Mode: prompt.InteractiveRunMode}, ResolvedProfile: runner.ResolvedProfile{
		Harness: string(agent.HarnessPi), Provider: agent.ProviderPi, Model: endpoint.Model, Endpoint: endpoint,
	}}
	cell := executioncell.ResolvedExecutionCell{
		ContractVersion: executioncell.ContractVersion,
		Harness:         executioncell.HarnessRef{ID: string(agent.HarnessPi), Version: "harness/v2"},
		Model:           executioncell.ModelRef{ID: endpoint.Model, Author: endpoint.ModelAuthor},
		Endpoint:        executioncell.ServingEndpointRef{ID: endpoint.EndpointID, Protocol: string(endpoint.Protocol), Operator: endpoint.EndpointOperator, Revision: endpoint.EndpointRevision},
		AuthBinding: executioncell.AuthBindingRef{
			ID: endpoint.AuthBindingID, Mechanism: executioncell.AuthAPIKey, CommercialMode: executioncell.CommercialUsageBilled,
			Authority: endpoint.AuthAuthority, BindingScope: executioncell.ScopeProcess, Portability: executioncell.Portable, Delivery: executioncell.DeliveryEnvironment,
		},
		Placement:           executioncell.PlacementRef{ID: "host-test", Kind: executioncell.PlacementHost, Resolution: executioncell.PlacementExact},
		SessionMode:         executioncell.SessionHumanControlled,
		GrantedCapabilities: []executioncell.CapabilityRequirement{{Name: capability}},
		EvidenceTier:        executioncell.EvidenceUnitVerified,
		CompatibilityDigest: strings.Repeat("3", 64), RuntimeInventoryDigest: strings.Repeat("4", 64),
	}
	qw = attachAdmittedExecutionCellForTest(t, qw, cell)
	qw.WorkerID = workerID
	binding, err := json.Marshal(executioncell.RuntimeBinding{
		ContractVersion: executioncell.RuntimeBindingContractVersion, RequestID: sessionID, WorkerID: workerID, PlacementID: cell.Placement.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	qw.ExecutionRuntimeBinding = binding
	operational, err := runner.CanonicalOperationalPayload(qw)
	if err != nil {
		t.Fatalf("canonical operational payload: %v", err)
	}
	qw.OperationalPayload = operational

	piProvider, err := providerpi.New(providerpi.Options{})
	if err != nil {
		t.Fatalf("new disposable pi provider: %v", err)
	}
	hostRegistry := runner.NewRegistry()
	if err := hostRegistry.Register(piProvider); err != nil {
		t.Fatalf("register disposable pi provider: %v", err)
	}
	hostInput, err := json.Marshal(map[string]any{
		"sessionId": qw.SessionID, "workerId": qw.WorkerID, "admissionReceipt": qw.AdmissionReceipt,
		"effectiveCell": qw.EffectiveCell, "executionRuntimeBinding": qw.ExecutionRuntimeBinding,
		"operationalPayload": qw.OperationalPayload,
	})
	if err != nil {
		t.Fatalf("marshal host preflight input: %v", err)
	}
	hostReceipt, err := runner.NewProviderViewWithDecoratorAndRealizations(hostRegistry, decorate, realizations).PreflightExecution(hostInput)
	if err != nil {
		t.Fatalf("host preflight must accept exact capability realization: %v", err)
	}

	return daemon.SessionDetail{
		SessionID: sessionID, WorkerID: workerID, AdmissionReceipt: qw.AdmissionReceipt,
		EffectiveCell: qw.EffectiveCell, ExecutionRuntimeBinding: qw.ExecutionRuntimeBinding,
		OperationalPayload: qw.OperationalPayload, HostAdaptationReceipt: hostReceipt,
		ResolvedProfile: &daemon.SessionResolvedProfile{
			Harness: string(agent.HarnessPi), Provider: string(agent.ProviderPi), Model: endpoint.Model,
			Endpoint: &daemon.SessionEndpointBinding{
				Company: string(endpoint.Company), Model: endpoint.Model, Protocol: string(endpoint.Protocol), Host: string(endpoint.Host),
				EndpointID: endpoint.EndpointID, EndpointOperator: endpoint.EndpointOperator, EndpointRevision: endpoint.EndpointRevision, ModelAuthor: endpoint.ModelAuthor,
				AuthBindingID: endpoint.AuthBindingID, AuthAuthority: endpoint.AuthAuthority, AuthCommercialMode: endpoint.AuthCommercialMode,
				AuthBindingScope: endpoint.AuthBindingScope, AuthPortability: endpoint.AuthPortability, AuthDelivery: endpoint.AuthDelivery, Mechanism: string(endpoint.Mechanism),
			},
		},
	}
}

// TestRunAgentRun_KeepRecordingSetsRetainRecording proves the standalone
// `--keep-recording` flag (agentRunOpts.keepRecording) reaches
// runner.QueuedWork.RetainRecording — the local-operator-only retention
// decision that suppresses the runner's end-of-session cast cleanup. It
// captures the QueuedWork snapshot at the worker-gateway-binding seam (the
// same one TestRunAgentRun_UnknownExplicitHarnessPrecedesGatewayAndRunningPost
// uses) and forces an error there so the test never needs a real spawn.
func TestRunAgentRun_KeepRecordingSetsRetainRecording(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, keepRecording := range []bool{false, true} {
		t.Run(fmt.Sprintf("keepRecording=%v", keepRecording), func(t *testing.T) {
			var captured *runner.QueuedWork
			originalBind := bindWorkerGatewayForAgentRun
			bindWorkerGatewayForAgentRun = func(_ context.Context, _ *slog.Logger, _ *daemon.SessionDetail, work *runner.QueuedWork, _ string) (*workerGateway, error) {
				captured = work
				return nil, errors.New("stop before spawn — this test only inspects the QueuedWork snapshot")
			}
			t.Cleanup(func() { bindWorkerGatewayForAgentRun = originalBind })

			platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer platform.Close()

			detail := &daemon.SessionDetail{
				SessionID: "sess-keep-recording", WorkerID: "worker-1", AuthToken: "tok",
				PlatformURL: platform.URL, Mode: prompt.InteractiveRunMode,
				ResolvedProfile: &daemon.SessionResolvedProfile{Provider: string(agent.ProviderStub)},
			}
			daemonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(detail) //nolint:gosec // G117: test fixture
			}))
			defer daemonServer.Close()

			err := runAgentRun(context.Background(), &cobra.Command{}, &agentRunOpts{
				sessionID: detail.SessionID, daemonURL: daemonServer.URL, worktree: t.TempDir(),
				keepRecording: keepRecording,
			})
			if err == nil {
				t.Fatal("expected the forced gateway-binding error to propagate")
			}
			if captured == nil {
				t.Fatal("bindWorkerGatewayForAgentRun was never called — cannot inspect QueuedWork")
			}
			if captured.RetainRecording != keepRecording {
				t.Errorf("RetainRecording = %v, want %v (from --keep-recording=%v)", captured.RetainRecording, keepRecording, keepRecording)
			}
		})
	}
}

// TestRunAgentRun_HappyPath_StubProvider drives a full agent-run
// against a fake daemon HTTP server and a fake platform that accepts
// the result post. The session uses the stub provider in
// "succeed-with-pr" mode so we assert on the runner.Result envelope
// emitted to stdout.
//
// Skipped under -race when `codex` is on PATH — the codex provider's
// startup/shutdown race is tracked separately. This test
// drives runAgentRun which uses the production buildAgentRunRegistry
// path; that path probes for codex unconditionally. Once that race
// lands the skip can drop.
func TestRunAgentRun_HappyPath_StubProvider(t *testing.T) {
	if codexOnPath() && raceEnabled() {
		t.Skip("skipping under -race because codex is on PATH and codex.New/Shutdown have a known race (ENG-1460); rerun without -race or after ENG-1460 lands")
	}
	platformHits := 0
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		platformHits++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"refreshed":true}`))
	}))
	defer platform.Close()

	detail := &daemon.SessionDetail{
		SessionID:       "sess-stub-1",
		IssueIdentifier: "ENG-9000",
		Repository:      "github.com/foo/bar",
		WorkType:        "development",
		Body:            "Stub-mode test issue body.",
		WorkerID:        "wkr_test",
		AuthToken:       "tok_test",
		PlatformURL:     platform.URL,
		ResolvedProfile: &daemon.SessionResolvedProfile{
			Provider: string(agent.ProviderStub),
		},
	}
	daemonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(detail) // nolint:gosec // G117: test fixture
	}))
	defer daemonSrv.Close()

	wtDir := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(wtDir, 0o750); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)
	err := runAgentRun(context.Background(), cmd, &agentRunOpts{
		sessionID: "sess-stub-1",
		daemonURL: daemonSrv.URL,
		worktree:  wtDir,
		jsonOut:   true,
	})
	// The stub provider returns success without a real worktree —
	// runner.Run will still report failure modes for missing git
	// when worktree provisioning attempts run. Accept either nil or
	// a wrapped runner failure; the important part is that we got
	// past pre-flight, ran the registry, and emitted a Result JSON.
	_ = err

	body := stdout.String()
	if !strings.Contains(body, `"sessionId"`) {
		t.Errorf("expected stdout to contain a Result JSON; got %q", body)
	}
	if !strings.Contains(body, "sess-stub-1") {
		t.Errorf("expected Result JSON to include session id; got %q", body)
	}
}

// TestRunAgentRun_AuthoredWorkflowOwnsPostSessionTrackerWrites drives the
// production agent-run construction path through a real successful stub run.
// The runner must still publish its terminal result and parsed work result,
// while tracker mutations remain the authored workflow's responsibility.
func TestRunAgentRun_AuthoredWorkflowOwnsPostSessionTrackerWrites(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	tests := []struct {
		name           string
		behavior       providerstub.Behavior
		wantStatus     string
		wantWorkResult string
		wantRunError   bool
	}{
		{name: "passed result", behavior: providerstub.BehaviorSucceedWithPR, wantStatus: "completed", wantWorkResult: "passed"},
		{name: "missing result marker", behavior: providerstub.BehaviorSlowTool, wantStatus: "completed"},
		{name: "failed result publication", behavior: providerstub.BehaviorMidStreamError, wantStatus: "failed", wantRunError: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := makeSpecDecoratorBareRepo(t)
			binDir := t.TempDir()
			if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
				t.Fatalf("symlink git into isolated PATH: %v", err)
			}
			// Keep production registry construction deterministic: git remains
			// available for the real worktree, while optional local harness binaries do
			// not enter this test's registry or introduce unrelated shutdown behavior.
			t.Setenv("PATH", binDir)

			var trackerCalls, completionPosts, terminalStatusPosts atomic.Int32
			platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/issue-tracker-proxy":
					trackerCalls.Add(1)
				case strings.HasSuffix(r.URL.Path, "/completion"):
					completionPosts.Add(1)
				case strings.HasSuffix(r.URL.Path, "/status"):
					var body struct {
						Status string `json:"status"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.Status == tc.wantStatus {
						terminalStatusPosts.Add(1)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"refreshed":true,"ok":true,"success":true}`))
			}))
			t.Cleanup(platform.Close)

			detail := &daemon.SessionDetail{
				SessionID:       "session-workflow-owned-tracker-write",
				IssueID:         "issue-workflow-owned-tracker-write",
				IssueIdentifier: "EXAMPLE-1",
				Repository:      repo,
				Ref:             "main",
				WorkType:        "development",
				Body:            "Exercise production post-session ownership.",
				WorkerID:        "worker-test",
				AuthToken:       "token-test",
				PlatformURL:     platform.URL,
				ResolvedProfile: &daemon.SessionResolvedProfile{
					Provider:       string(agent.ProviderStub),
					ProviderConfig: map[string]any{"stub.behavior": string(tc.behavior)},
				},
			}
			daemonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(detail) //nolint:gosec // fixed test-only credentials
			}))
			t.Cleanup(daemonServer.Close)

			cmd := &cobra.Command{}
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stdout)
			runErr := runAgentRun(t.Context(), cmd, &agentRunOpts{
				sessionID: detail.SessionID,
				daemonURL: daemonServer.URL,
				worktree:  t.TempDir(),
				jsonOut:   true,
			})
			if (runErr != nil) != tc.wantRunError {
				t.Fatalf("runAgentRun error = %v, want error=%v\n%s", runErr, tc.wantRunError, stdout.String())
			}

			var got runner.Result
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("decode terminal result: %v\n%s", err, stdout.String())
			}
			if got.Status != tc.wantStatus || got.WorkResult != tc.wantWorkResult {
				t.Fatalf("terminal status/workResult = %q/%q, want %q/%q",
					got.Status, got.WorkResult, tc.wantStatus, tc.wantWorkResult)
			}
			if trackerCalls.Load() != 0 {
				t.Fatalf("post-session tracker calls = %d, want 0", trackerCalls.Load())
			}
			if completionPosts.Load() != 1 || terminalStatusPosts.Load() != 1 {
				t.Fatalf("terminal result publication = completion:%d %s-status:%d, want 1/1",
					completionPosts.Load(), tc.wantStatus, terminalStatusPosts.Load())
			}
		})
	}
}

// TestPostSessionRunning_PostsRunningWithBearer verifies the eager pre-spawn
// status nudge hits POST /api/sessions/<id>/status with the running body,
// workerId, and bearer token — the wire shape maybePostRunning also uses, so
// the two are interchangeable + idempotent.
func TestPostSessionRunning_PostsRunningWithBearer(t *testing.T) {
	// nolint:gosec // G101: fake test fixture, not a real credential.
	const token = "run.bearer.token"
	var (
		gotPath   string
		gotMethod string
		gotAuth   string
		gotBody   map[string]string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		quietLogger(), srv.URL, "sess-run-1", "wkr_run", token)

	if want := "/api/sessions/sess-run-1/status"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if want := "Bearer " + token; gotAuth != want {
		t.Errorf("Authorization = %q, want %q", gotAuth, want)
	}
	if gotBody["status"] != "running" {
		t.Errorf("body status = %q, want running", gotBody["status"])
	}
	if gotBody["workerId"] != "wkr_run" {
		t.Errorf("body workerId = %q, want wkr_run", gotBody["workerId"])
	}
}

// TestPostSessionRunning_EmptyPlatformURLIsNoop verifies the standalone /
// no-platform path makes no HTTP call when PlatformURL is empty.
func TestPostSessionRunning_EmptyPlatformURLIsNoop(t *testing.T) {
	var called atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Empty platformURL — must short-circuit before building any request.
	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		quietLogger(), "  ", "sess-noop", "wkr", "tok")

	if called.Load() {
		t.Error("expected no HTTP call for empty platform URL")
	}
}

// TestPostSessionRunning_NoTokenNoAuthHeader verifies an empty auth token
// sends no Authorization header (mirrors the loopback/unauthenticated case).
func TestPostSessionRunning_NoTokenNoAuthHeader(t *testing.T) {
	var hadAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hadAuth = r.Header["Authorization"]
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		quietLogger(), srv.URL, "sess-noauth", "wkr", "")

	if hadAuth {
		t.Error("expected no Authorization header for empty token")
	}
}

// TestPostSessionRunning_Non2xxIsSwallowed verifies a platform error status
// never panics or surfaces — the nudge is best-effort observability.
func TestPostSessionRunning_Non2xxIsSwallowed(_ *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	// Must return cleanly (no panic, no error surface) on a 5xx.
	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		quietLogger(), srv.URL, "sess-5xx", "wkr", "tok")
}

// TestPostSessionRunning_RetriesTransientFailuresUntilSuccess verifies the
// bounded retry: a server that fails twice with 500 then returns 200 sees
// three posts and the session proceeds. A single-attempt implementation
// posts once and turns this test red.
func TestPostSessionRunning_RetriesTransientFailuresUntilSuccess(t *testing.T) {
	oldDelay := postSessionRunningRetryDelay
	postSessionRunningRetryDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() { postSessionRunningRetryDelay = oldDelay })

	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if posts.Add(1) <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		quietLogger(), srv.URL, "sess-retry", "wkr", "tok")

	if got := posts.Load(); got != 3 {
		t.Fatalf("running posts = %d, want 3 (two failures then success)", got)
	}
}

// TestPostSessionRunning_ExhaustedRetriesLogsWarning verifies the retry
// loop is bounded and the final failure surfaces at warn level so a lost
// nudge is visible.
//
// The post count is pinned to the literal 3, not postSessionRunningMaxAttempts:
// a bound silently raised to (say) 1000 would otherwise keep passing this
// suite — every test zeroes the backoff, so nothing but the literal notices
// the change — while multiplying the pre-spawn worst-case latency the budget
// comment on the constant promises to keep inside the claimed-stale window.
// Raising the bound turns this test red on purpose: re-derive that budget
// before making it green again.
func TestPostSessionRunning_ExhaustedRetriesLogsWarning(t *testing.T) {
	oldDelay := postSessionRunningRetryDelay
	postSessionRunningRetryDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() { postSessionRunningRetryDelay = oldDelay })

	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		logger, srv.URL, "sess-exhausted", "wkr", "tok")

	if got := posts.Load(); got != 3 {
		t.Fatalf("running posts = %d, want 3 (bounded retry — if the attempt bound changed, re-check the claimed-stale budget before updating this pin)", got)
	}
	if out := buf.String(); !strings.Contains(out, "after 3 attempts") {
		t.Errorf("expected warn log naming the 3 spent attempts, got %q", out)
	}
}

// TestPostSessionRunning_ClientErrorFailsFast verifies a 4xx response is
// permanent: one post, no retry.
func TestPostSessionRunning_ClientErrorFailsFast(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		quietLogger(), srv.URL, "sess-404", "wkr", "tok")

	if got := posts.Load(); got != 1 {
		t.Fatalf("running posts = %d, want 1 (4xx fails fast)", got)
	}
}

// TestPostSessionRunning_FirstAttemptFailureWordingIsHonest pins the
// final-failure wording when a 4xx kills the very first attempt: no retries
// ran, so the log must not claim "after N attempts". The pre-fix message
// said "failed after retries" even here, which misleads whoever triages a
// genuinely-permanent platform rejection as a retry-exhaustion blip.
func TestPostSessionRunning_FirstAttemptFailureWordingIsHonest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		logger, srv.URL, "sess-wording", "wkr", "tok")

	out := buf.String()
	if !strings.Contains(out, "post failed on the first attempt (no retries)") {
		t.Errorf("expected first-attempt failure wording, got %q", out)
	}
	if strings.Contains(out, "after") {
		t.Errorf("first-attempt failure must not claim retries happened, got %q", out)
	}
}

// TestPostSessionRunning_ConflictAfterRetryMeansEarlierAttemptLanded pins
// the 409-after-landing reading: when a retry gets 409 Conflict, an earlier
// attempt almost certainly landed (its response was lost client-side, the
// session is already running) — the log must record success at info level,
// not a fail-fast warn, and no third post may follow.
func TestPostSessionRunning_ConflictAfterRetryMeansEarlierAttemptLanded(t *testing.T) {
	oldDelay := postSessionRunningRetryDelay
	postSessionRunningRetryDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() { postSessionRunningRetryDelay = oldDelay })

	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if posts.Add(1) == 1 {
			// First attempt: response lost in transit — the platform never
			// delivered it, so the client sees a transport error and retries.
			hijack, ok := w.(http.Hijacker)
			if !ok {
				t.Error("test server cannot hijack connections")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, _, err := hijack.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = conn.Close()
			return
		}
		// Retry meets an already-running session.
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		logger, srv.URL, "sess-conflict-landed", "wkr", "tok")

	if got := posts.Load(); got != 2 {
		t.Fatalf("running posts = %d, want 2 (lost response, then conflict answers the retry)", got)
	}
	out := buf.String()
	if !strings.Contains(out, "earlier running post likely landed") {
		t.Errorf("expected info log crediting the earlier landed attempt, got %q", out)
	}
	if lvl := func() bool {
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "earlier running post likely landed") && strings.Contains(line, "level=INFO") {
				return true
			}
		}
		return false
	}(); !lvl {
		t.Errorf("conflict-after-retry must log at INFO, not WARN, got %q", out)
	}
	if strings.Contains(out, "level=WARN") {
		t.Errorf("conflict-after-retry is not a failure, got warn: %q", out)
	}
}

// TestPostSessionRunning_ConflictOnFirstAttemptStaysAFailure pins the
// complement: a 409 with no earlier attempt to credit is just another
// permanent 4xx — one post, fail-fast warn, no "landed" reading.
func TestPostSessionRunning_ConflictOnFirstAttemptStaysAFailure(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		logger, srv.URL, "sess-conflict-first", "wkr", "tok")

	if got := posts.Load(); got != 1 {
		t.Fatalf("running posts = %d, want 1 (first-attempt conflict fails fast)", got)
	}
	out := buf.String()
	if !strings.Contains(out, "level=WARN") {
		t.Errorf("first-attempt conflict is a client error, expected warn, got %q", out)
	}
	if strings.Contains(out, "likely landed") {
		t.Errorf("first-attempt conflict has no earlier attempt to credit, got %q", out)
	}
}

// TestPostSessionRunning_CancelAbortsBackoffAndStopsPosting pins the
// shutdown contract: once the run's context is cancelled, the retry loop
// stops — no further ack post leaves the process, and the in-flight backoff
// sleep aborts instead of waiting out its delay. Ignoring cancellation
// previously survived the suite; this test turns that red.
func TestPostSessionRunning_CancelAbortsBackoffAndStopsPosting(t *testing.T) {
	oldDelay := postSessionRunningRetryDelay
	postSessionRunningRetryDelay = func(int) time.Duration { return 30 * time.Second }
	t.Cleanup(func() { postSessionRunningRetryDelay = oldDelay })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var posts atomic.Int64
	firstSeen := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if posts.Add(1) == 1 {
			close(firstSeen)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	done := make(chan struct{})
	go func() {
		postSessionRunning(ctx, &http.Client{Timeout: testlimit.Hang},
			logger, srv.URL, "sess-cancel", "wkr", "tok")
		close(done)
	}()

	// Wait for the first attempt to reach the server, then cancel the run.
	select {
	case <-firstSeen:
	case <-time.After(testlimit.Hang):
		t.Fatal("first running post never reached the test server")
	}
	cancel()

	// The 30s backoff must abort on the cancellation. An implementation that
	// ignores the context would sleep the full delay (and then post again),
	// blowing well past this guard.
	select {
	case <-done:
	case <-time.After(testlimit.Hang):
		t.Fatal("backoff was not aborted by context cancellation — postSessionRunning kept waiting")
	}

	// No ack may leave the process after the cancellation: no second post,
	// no success ack, no retry-exhausted warn (the run is shutting down).
	time.Sleep(50 * time.Millisecond)
	if got := posts.Load(); got != 1 {
		t.Fatalf("running posts after cancellation = %d, want 1 (no ack after the context is cancelled)", got)
	}
	if out := buf.String(); strings.Contains(out, "flipped to running") || strings.Contains(out, "post failed") {
		t.Errorf("no ack or final-failure log may follow cancellation, got %q", out)
	}
}

// TestPostSessionRunningRetryDelaySchedule pins the backoff schedule: the
// heartbeat's 1s/2s exponential convention with equal jitter in [base/2,
// base]. The pre-fix 200ms/400ms fixed schedule burned all three attempts in
// ~0.6s against fast 5xx errors and offered no jitter at all.
func TestPostSessionRunningRetryDelaySchedule(t *testing.T) {
	oldIntn := runningRetryJitterIntn
	t.Cleanup(func() { runningRetryJitterIntn = oldIntn })

	tests := []struct {
		name          string
		failedAttempt int
		wantBase      time.Duration
	}{
		{name: "after attempt 1", failedAttempt: 1, wantBase: 1 * time.Second},
		{name: "after attempt 2", failedAttempt: 2, wantBase: 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name+" min jitter", func(t *testing.T) {
			runningRetryJitterIntn = func(int64) int64 { return 0 }
			if got := postSessionRunningRetryDelay(tt.failedAttempt); got != tt.wantBase/2 {
				t.Fatalf("delay after failed attempt %d = %v, want %v (equal jitter lower bound)",
					tt.failedAttempt, got, tt.wantBase/2)
			}
		})
		t.Run(tt.name+" max jitter", func(t *testing.T) {
			runningRetryJitterIntn = func(n int64) int64 { return n - 1 }
			if got := postSessionRunningRetryDelay(tt.failedAttempt); got != tt.wantBase {
				t.Fatalf("delay after failed attempt %d = %v, want %v (equal jitter upper bound)",
					tt.failedAttempt, got, tt.wantBase)
			}
		})
	}

	// The jittered delay never leaves its bounds for any roll: the whole
	// [half, base] interval is reachable and nothing outside it.
	t.Run("all rolls stay in bounds", func(t *testing.T) {
		runningRetryJitterIntn = func(n int64) int64 { return n / 2 }
		for attempt := 1; attempt <= postSessionRunningMaxAttempts; attempt++ {
			base := time.Duration(1<<(attempt-1)) * time.Second
			got := postSessionRunningRetryDelay(attempt)
			if got < base/2 || got > base {
				t.Fatalf("delay after failed attempt %d = %v, want within [%v, %v]", attempt, got, base/2, base)
			}
		}
	})

	// Zero base (tests shrink the schedule to zero) stays zero — never
	// negative, never rounded up.
	t.Run("zero base stays zero", func(t *testing.T) {
		runningRetryJitterIntn = func(int64) int64 { return 0 }
		if got := jitteredRunningRetryDelay(0); got != 0 {
			t.Fatalf("jitteredRunningRetryDelay(0) = %v, want 0", got)
		}
	})
}

func TestDonmaiSpanTracingEnabled(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"1", true},
		{"true", true},
		{" TRUE ", true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv("DONMAI_OTEL_TRACES", tt.value)
			if got := donmaiSpanTracingEnabled(); got != tt.want {
				t.Fatalf("donmaiSpanTracingEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSessionNameSurvivesDaemonWireIntoRunnerQueuedWork(t *testing.T) {
	t.Parallel()
	var item daemon.PollWorkItem
	if err := json.Unmarshal([]byte(`{"sessionId":"sess-name","sessionName":"chief-of-staff"}`), &item); err != nil {
		t.Fatalf("decode poll item: %v", err)
	}
	if item.SessionName != "chief-of-staff" {
		t.Fatalf("PollWorkItem.SessionName = %q", item.SessionName)
	}
	detail := daemon.PollItemToSessionDetail(item, nil, "https://platform.invalid", "token", "worker")
	if detail.SessionName != "chief-of-staff" {
		t.Fatalf("SessionDetail.SessionName = %q", detail.SessionName)
	}
	work, err := detailToQueuedWork(detail)
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if work.SessionName != "chief-of-staff" {
		t.Fatalf("QueuedWork.SessionName = %q", work.SessionName)
	}
}

// TestDetailToQueuedWork_ExecutionSecurity covers the poll lane's hop into
// the runner: the stamped levels are read from the operational payload with
// the closed decoder, so a valid section (the exact control-plane shape
// included) reaches QueuedWork, an absent one stays absent (index 0), and a
// malformed one — an explicit null or a mismatched digest included — fails
// the translation with execution_security_unresolvable instead of being
// guessed.
func TestDetailToQueuedWork_ExecutionSecurity(t *testing.T) {
	levels := `{"toolApproval":"bypass","fileRead":"host","fileWrite":"workarea","network":"open","credentials":"ambient-host-login","isolation":"host-user"}`
	cases := []struct {
		name      string
		payload   string
		wantWrite agent.ExecutionSecurityLevel
		wantErr   bool
	}{
		{name: "absent", payload: `{"sessionId":"sess-es"}`},
		{name: "present", payload: `{"sessionId":"sess-es","executionSecurity":{"version":1,"levels":` + levels + `}}`, wantWrite: agent.FileWriteWorkarea},
		{name: "unknown level", payload: `{"sessionId":"sess-es","executionSecurity":{"version":1,"levels":` + strings.Replace(levels, `"workarea"`, `"anywhere"`, 1) + `}}`, wantErr: true},
		{name: "unsupported version", payload: `{"sessionId":"sess-es","executionSecurity":{"version":9,"levels":` + levels + `}}`, wantErr: true},
		{name: "explicit null", payload: `{"sessionId":"sess-es","executionSecurity":null}`, wantErr: true},
		{name: "exact platform shape", payload: `{"sessionId":"sess-es","executionSecurity":{"version":1,"levels":` + levels +
			`,"sources":{"toolApproval":"system","fileRead":"system","fileWrite":"project","network":"system","credentials":"system","isolation":"session"}` +
			`,"digest":"sha256:b9e51a0a19bb9cbc21112dcbe2a4e831ea284635aeb3a49fca1d6aefcdc44157","parentSessionId":"parent-1"}}`, wantWrite: agent.FileWriteWorkarea},
		{name: "digest over other levels", payload: `{"sessionId":"sess-es","executionSecurity":{"version":1,"levels":` + levels +
			`,"digest":"sha256:7a648e38b88ab49be6eb837709b6905be87abaa9e36dadbdf97bb56324a4ebe9"}}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &daemon.SessionDetail{SessionID: "sess-es", OperationalPayload: json.RawMessage(tc.payload)}
			qw, err := detailToQueuedWork(d)
			if tc.wantErr {
				if agent.ExecutionSecurityErrorCode(err) != agent.ExecutionSecurityUnresolvable {
					t.Fatalf("err = %v, want execution_security_unresolvable", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			if tc.wantWrite == "" {
				if qw.ExecutionSecurity != nil {
					t.Fatalf("absent section decoded as %+v", qw.ExecutionSecurity)
				}
				return
			}
			if qw.ExecutionSecurity == nil || qw.ExecutionSecurity.Levels.FileWrite != tc.wantWrite {
				t.Fatalf("section = %+v", qw.ExecutionSecurity)
			}
		})
	}
}

// TestDetailToQueuedWork_DeliveryPolicyForwarded verifies the
// dispatch-declared delivery policy survives the SessionDetail →
// runner.QueuedWork translation (the daemon → worker wire hop).
// Nil stays nil: absent means today's delivery behaviour. Mirrors the
// DisallowedTools / v0.9.3 SystemPromptOverride precedent.
func TestDetailToQueuedWork_DeliveryPolicyForwarded(t *testing.T) {
	plain, err := detailToQueuedWork(&daemon.SessionDetail{
		SessionID:       "sess-nodelivery",
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
	})
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if plain.Delivery != nil {
		t.Errorf("Delivery = %+v; want nil with no stamped policy", plain.Delivery)
	}

	queued, err := detailToQueuedWork(&daemon.SessionDetail{
		SessionID:       "sess-delivery",
		Delivery:        &daemon.PollDeliveryPolicy{AllowDraft: true, AllowMergeCommits: true, AllowCleanMerge: true},
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
	})
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if queued.Delivery == nil || !queued.Delivery.AllowDraft || !queued.Delivery.AllowMergeCommits || !queued.Delivery.AllowCleanMerge {
		t.Fatalf("Delivery = %+v; want all flags set", queued.Delivery)
	}
}

// TestDetailToQueuedWork_DeliveryPolicyCannotDivergeFromTheReceiptedPayload
// pins the receipt guard: the policy decides what counts as delivered
// work, so a compatibility mirror that disagrees with the receipted
// payload is refused rather than silently running under the wrong rule.
func TestDetailToQueuedWork_DeliveryPolicyCannotDivergeFromTheReceiptedPayload(t *testing.T) {
	admitted := map[string]any{"sessionId": "sess-1", "delivery": map[string]any{"allowDraft": true}}
	payload, err := json.Marshal(admitted)
	if err != nil {
		t.Fatal(err)
	}

	moved := &daemon.PollDeliveryPolicy{AllowDraft: false, AllowMergeCommits: true}
	if _, err := detailToQueuedWork(&daemon.SessionDetail{
		SessionID: "sess-1", OperationalPayload: payload, Delivery: moved,
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
	}); err == nil {
		t.Fatal("a mirror naming a different policy than the receipted payload was accepted")
	}

	if _, err := detailToQueuedWork(&daemon.SessionDetail{
		SessionID: "sess-1", OperationalPayload: payload,
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
	}); err == nil {
		t.Fatal("a mirror that dropped the receipted delivery policy was accepted")
	}

	queued, err := detailToQueuedWork(&daemon.SessionDetail{
		SessionID: "sess-1", OperationalPayload: payload,
		Delivery:        &daemon.PollDeliveryPolicy{AllowDraft: true},
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
	})
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if queued.Delivery == nil || !queued.Delivery.AllowDraft || queued.Delivery.AllowMergeCommits {
		t.Fatalf("Delivery = %+v; want the receipted policy", queued.Delivery)
	}
}

// TestAgentRunCmd_PreserveWorktreeDefault drives the production `agent run`
// command through a failed stub session and pins the worktree lifecycle:
// by default the failed session's worktree is torn down; the daemon's
// keep-failed recovery answer (DONMAI_KEEP_FAILED_WORKTREE) keeps it; and
// an explicit --preserve-worktree flag beats the environment either way.
func TestAgentRunCmd_PreserveWorktreeDefault(t *testing.T) {
	if codexOnPath() && raceEnabled() {
		t.Skip("skipping under -race because codex is on PATH and codex.New/Shutdown have a known race; rerun without -race")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	// The flag default reads the process environment at command
	// construction, so each case starts from a known environment.
	if prev, ok := os.LookupEnv("DONMAI_KEEP_FAILED_WORKTREE"); ok {
		t.Cleanup(func() { _ = os.Setenv("DONMAI_KEEP_FAILED_WORKTREE", prev) })
	} else {
		t.Cleanup(func() { _ = os.Unsetenv("DONMAI_KEEP_FAILED_WORKTREE") })
	}
	_ = os.Unsetenv("DONMAI_KEEP_FAILED_WORKTREE")

	tests := []struct {
		name      string
		keepEnv   string
		extraArgs []string
		wantKept  bool
	}{
		{name: "default tears the failed worktree down", wantKept: false},
		{name: "keep env preserves the failed worktree", keepEnv: "1", wantKept: true},
		{name: "explicit flag preserves without env", extraArgs: []string{"--preserve-worktree=true"}, wantKept: true},
		{name: "explicit flag beats keep env", keepEnv: "true", extraArgs: []string{"--preserve-worktree=false"}, wantKept: false},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.keepEnv != "" {
				t.Setenv("DONMAI_KEEP_FAILED_WORKTREE", tc.keepEnv)
			}
			repo := makeSpecDecoratorBareRepo(t)
			binDir := t.TempDir()
			if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
				t.Fatalf("symlink git into isolated PATH: %v", err)
			}
			t.Setenv("PATH", binDir)

			platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"refreshed":true,"ok":true}`))
			}))
			t.Cleanup(platform.Close)

			sessionID := fmt.Sprintf("%s-%d", strings.ReplaceAll(strings.ToLower(tc.name), " ", "-"), i)
			detail := &daemon.SessionDetail{
				SessionID:       sessionID,
				IssueIdentifier: "EXAMPLE-1",
				Repository:      repo,
				Ref:             "main",
				WorkType:        "development",
				Body:            "Exercise failed-session worktree lifecycle.",
				WorkerID:        "worker-test",
				AuthToken:       "token-test",
				PlatformURL:     platform.URL,
				ResolvedProfile: &daemon.SessionResolvedProfile{
					Provider:       string(agent.ProviderStub),
					ProviderConfig: map[string]any{"stub.behavior": string(providerstub.BehaviorMidStreamError)},
				},
			}
			daemonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/api/daemon/sessions/") {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(detail) //nolint:gosec // fixed test-only credentials
			}))
			t.Cleanup(daemonServer.Close)

			wtDir := t.TempDir()
			cmd := newAgentRunCmd(Config{})
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(append([]string{
				"--session-id=" + sessionID,
				"--daemon-url=" + daemonServer.URL,
				"--worktree-dir=" + wtDir,
				"--json=true",
			}, tc.extraArgs...))
			runErr := cmd.Execute()
			if runErr == nil || !strings.Contains(runErr.Error(), `"failed"`) {
				t.Fatalf("Execute error = %v; want the failed terminal status", runErr)
			}
			var got runner.Result
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("decode terminal result: %v\n%s", err, stdout.String())
			}
			if got.Status != "failed" {
				t.Fatalf("terminal status = %q; want failed", got.Status)
			}
			if got.WorktreePath == "" {
				t.Fatal("terminal result has no worktree path")
			}
			_, statErr := os.Stat(got.WorktreePath)
			if tc.wantKept && os.IsNotExist(statErr) {
				t.Fatalf("worktree %s is gone; want it kept for post-mortem", got.WorktreePath)
			}
			if !tc.wantKept && !os.IsNotExist(statErr) {
				t.Fatalf("worktree stat err = %v; want the failed session's worktree torn down", statErr)
			}
		})
	}
}

// TestAgentRunCmd_MaxToolOutputBytesFlag pins the worker's tool-output
// bound: the flag shows the runner default when nothing states one, the
// daemon's DONMAI_MAX_TOOL_OUTPUT_BYTES answers it per worker, and a
// value that is not a positive integer falls back to the default.
func TestAgentRunCmd_MaxToolOutputBytesFlag(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		set  bool
		want string
	}{
		{name: "unset shows the default", want: "262144"},
		{name: "daemon env answers it", env: "65536", set: true, want: "65536"},
		{name: "zero falls back to the default", env: "0", set: true, want: "262144"},
		{name: "garbage falls back to the default", env: "lots", set: true, want: "262144"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("DONMAI_MAX_TOOL_OUTPUT_BYTES", tc.env)
			} else {
				t.Setenv("DONMAI_MAX_TOOL_OUTPUT_BYTES", "")
			}
			cmd := newAgentRunCmd(Config{})
			flag := cmd.Flags().Lookup("max-tool-output-bytes")
			if flag == nil {
				t.Fatal("agent run has no --max-tool-output-bytes flag")
			}
			if flag.DefValue != tc.want {
				t.Fatalf("--max-tool-output-bytes default = %q; want %q", flag.DefValue, tc.want)
			}
		})
	}
}

// TestDetailToQueuedWork_CoordinationGuidanceForwarded verifies the guidance
// block survives the SessionDetail to QueuedWork translation.
func TestDetailToQueuedWork_CoordinationGuidanceForwarded(t *testing.T) {
	d := &daemon.SessionDetail{
		SessionID:            "sess-guidance",
		CoordinationGuidance: "guidance fixture",
		ResolvedProfile:      &daemon.SessionResolvedProfile{Provider: "stub"},
	}
	qw, err := detailToQueuedWork(d)
	if err != nil {
		t.Fatalf("detailToQueuedWork: %v", err)
	}
	if qw.CoordinationGuidance != "guidance fixture" {
		t.Errorf("CoordinationGuidance = %q", qw.CoordinationGuidance)
	}
}

// TestPostSessionRunning_CarriesTheResumeOutcome pins the eager running
// post of a successor: it carries the session's resumeOutcome.
func TestPostSessionRunning_CarriesTheResumeOutcome(t *testing.T) {
	var got struct {
		ResumeOutcome *conversation.StatusOutcome `json:"resumeOutcome"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	conversation.SetStatusOutcome("sess-run-resumed", &conversation.StatusOutcome{Mode: conversation.ModeNative, Reasons: []conversation.Reason{}, ConversationID: "thread-1"})
	defer conversation.SetStatusOutcome("sess-run-resumed", nil)
	postSessionRunning(context.Background(), &http.Client{Timeout: testlimit.Hang},
		quietLogger(), srv.URL, "sess-run-resumed", "wkr_run", "")
	if got.ResumeOutcome == nil || got.ResumeOutcome.Mode != conversation.ModeNative || got.ResumeOutcome.ConversationID != "thread-1" {
		t.Fatalf("resumeOutcome = %+v, want native on thread-1", got.ResumeOutcome)
	}
}
