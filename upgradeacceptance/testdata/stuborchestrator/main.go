// Command stuborchestrator is a minimal HTTP orchestrator/receiver used by the
// container upgrade acceptance driver to dispatch one live headless seat onto
// the daemon and assert exact-once terminal commit across an N → N+1 restart.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type storedTerminal struct {
	Attempt    string
	BodyDigest string
	Revision   string
	Status     string
}

type server struct {
	sessionID string
	projectID string
	repoURL   string
	trigger   string
	started   string

	mu            sync.Mutex
	registrations int
	dispatched    bool
	refreshes     int
	stepBeats     int
	terminals     map[string]storedTerminal
	commitCounts  map[string]int
	totalCommits  int
}

func (s *server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	s.mu.Lock()
	s.registrations++
	n := s.registrations
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"workerId":              "worker-acceptance-" + strconv.Itoa(n),
		"runtimeToken":          "runtime-token-acceptance-" + strconv.Itoa(n),
		"runtimeTokenExpiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"heartbeatInterval":     5000,
		"pollInterval":          1000,
	})
}

func (s *server) handleWorkers(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/workers/register" {
		s.handleRegister(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/workers/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	switch parts[1] {
	case "heartbeat":
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "poll":
		s.mu.Lock()
		dispatch := !s.dispatched
		s.dispatched = true
		s.mu.Unlock()
		if !dispatch {
			writeJSON(w, http.StatusOK, map[string]any{"work": []any{}})
			return
		}
		item := map[string]any{
			"sessionId":  s.sessionID,
			"projectId":  s.projectID,
			"repository": s.repoURL,
			"ref":        "main",
			"workType":   "acceptance",
			"body":       "hold headless seat across daemon upgrade",
			"resolvedProfile": map[string]any{
				"harness":  "pi",
				"provider": "pi",
			},
			"env": map[string]string{
				"FAKE_HARNESS_TRIGGER":      s.trigger,
				"FAKE_HARNESS_STARTED":      s.started,
				"FAKE_HARNESS_TRIGGER_WAIT": "5m",
				"FAKE_HARNESS_REPLY":        "ok",
			},
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"work":              []any{item},
			"preClaimed":        true,
			"claimedSessionIds": []string{s.sessionID},
		})
	default:
		http.NotFound(w, r)
	}
}

func (s *server) handleSessions(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	sessionID, route := parts[0], parts[1]
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 2<<20))

	s.mu.Lock()
	defer s.mu.Unlock()

	switch route {
	case "lock-refresh":
		s.refreshes++
		if _, done := s.terminals[sessionID]; done {
			writeJSON(w, http.StatusOK, map[string]any{"refreshed": false, "stop": true})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"refreshed": true})
	case "step-heartbeat":
		s.stepBeats++
		writeJSON(w, http.StatusOK, map[string]any{"stored": true})
	case "activity", "completion", "nack":
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "status":
		var payload struct {
			Status  string `json:"status"`
			Attempt string `json:"attempt"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil || payload.Status == "" {
			http.Error(w, "status is required", http.StatusBadRequest)
			return
		}
		if payload.Status == "running" {
			writeJSON(w, http.StatusOK, map[string]any{"observed": true})
			return
		}
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])
		if prev, exists := s.terminals[sessionID]; exists {
			if prev.Attempt == payload.Attempt && prev.BodyDigest == digest {
				writeJSON(w, http.StatusOK, map[string]any{
					"committed": true, "revision": prev.Revision, "replay": true,
				})
				return
			}
			http.Error(w, "terminal status conflict", http.StatusConflict)
			return
		}
		rev := "rev-" + digest[:12]
		s.terminals[sessionID] = storedTerminal{
			Attempt:    payload.Attempt,
			BodyDigest: digest,
			Revision:   rev,
			Status:     payload.Status,
		}
		s.commitCounts[sessionID]++
		s.totalCommits++
		writeJSON(w, http.StatusOK, map[string]any{"committed": true, "revision": rev})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (s *server) handleState(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	statuses := make(map[string]string, len(s.terminals))
	for id, t := range s.terminals {
		statuses[id] = t.Status
	}
	commits := make(map[string]int, len(s.commitCounts))
	for id, n := range s.commitCounts {
		commits[id] = n
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"registrations":            s.registrations,
		"dispatched":               s.dispatched,
		"refreshes":                s.refreshes,
		"stepBeats":                s.stepBeats,
		"totalTerminalCommits":     s.totalCommits,
		"terminalCommitsBySession": commits,
		"terminalStatusBySession":  statuses,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "listen address")
	addrFile := flag.String("addr-file", "", "write http://host:port to this path once listening")
	sessionID := flag.String("session-id", "11111111-1111-4111-8111-111111111111", "session id to dispatch")
	projectID := flag.String("project-id", "acceptance-proj", "project id to dispatch")
	repoURL := flag.String("repo", "", "repository URL to dispatch")
	trigger := flag.String("trigger", "", "FAKE_HARNESS_TRIGGER path")
	started := flag.String("started", "", "FAKE_HARNESS_STARTED path")
	flag.Parse()

	s := &server{
		sessionID:    *sessionID,
		projectID:    *projectID,
		repoURL:      *repoURL,
		trigger:      *trigger,
		started:      *started,
		terminals:    make(map[string]storedTerminal),
		commitCounts: make(map[string]int),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/workers/", s.handleWorkers)
	mux.HandleFunc("/api/sessions/", s.handleSessions)
	mux.HandleFunc("/_acceptance/state", s.handleState)

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "stuborchestrator listen: %v\n", err)
		os.Exit(1)
	}
	url := "http://" + ln.Addr().String()
	if *addrFile != "" {
		if err := os.WriteFile(*addrFile, []byte(url+"\n"), 0o600); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "stuborchestrator write addr file: %v\n", err)
			os.Exit(1)
		}
	}
	if err := http.Serve(ln, mux); err != nil { //nolint:gosec // localhost acceptance stub
		_, _ = fmt.Fprintf(os.Stderr, "stuborchestrator serve: %v\n", err)
		os.Exit(1)
	}
}
