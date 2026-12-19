package afclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestDaemonClient_GetSessions exercises GET /api/daemon/sessions through the
// real HTTP client, asserting the enrichment fields (worktreePath /
// projectName / repository) decode onto DaemonSessionHandle.
func TestDaemonClient_GetSessions(t *testing.T) {
	t.Parallel()
	fixture := []DaemonSessionHandle{
		{
			SessionID:    "sess-1",
			PID:          4242,
			AcceptedAt:   "2026-06-13T14:00:00Z",
			State:        "running",
			WorktreePath: "/home/u/.donmai/worktrees/sess-1",
			ProjectName:  "acme",
			Repository:   "github.com/acme/web",
		},
		{SessionID: "sess-2", State: "starting"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/sessions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	}))
	t.Cleanup(srv.Close)

	c := NewDaemonClientFromURL(srv.URL)
	got, err := c.GetSessions()
	if err != nil {
		t.Fatalf("GetSessions: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 sessions, got %d", len(got))
	}
	h := got[0]
	if h.WorktreePath != fixture[0].WorktreePath {
		t.Errorf("worktreePath = %q, want %q", h.WorktreePath, fixture[0].WorktreePath)
	}
	if h.ProjectName != "acme" {
		t.Errorf("projectName = %q, want acme", h.ProjectName)
	}
	if h.Repository != "github.com/acme/web" {
		t.Errorf("repository = %q", h.Repository)
	}
	// The unenriched second handle decodes with empty enrichment fields.
	if got[1].WorktreePath != "" || got[1].ProjectName != "" {
		t.Errorf("second handle should have empty enrichment, got %#v", got[1])
	}
}

// TestDaemonClient_GetSessions_Error maps a non-2xx to an error.
func TestDaemonClient_GetSessions_Error(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	c := NewDaemonClientFromURL(srv.URL)
	if _, err := c.GetSessions(); err == nil {
		t.Fatal("want error on 500, got nil")
	}
}

// TestDaemonClient_GetSessions_DisplayMetadata decodes the additive session
// display identity (loop driver, resolved model, vendor, workflow) the
// daemon projects onto its session handles. An old daemon omits the fields;
// they decode as empty and the reader layer renders them as unknown.
func TestDaemonClient_GetSessions_DisplayMetadata(t *testing.T) {
	t.Parallel()
	fixture := []DaemonSessionHandle{
		{
			SessionID: "sess-1", State: "running",
			Harness: "loop-driver", Model: "model-id",
			ModelProvider: "vendor", WorkType: "development",
		},
		{SessionID: "sess-old", State: "running"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/sessions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	}))
	t.Cleanup(srv.Close)

	got, err := NewDaemonClientFromURL(srv.URL).GetSessions()
	if err != nil {
		t.Fatalf("GetSessions: %v", err)
	}
	h := got[0]
	if h.Harness != "loop-driver" || h.Model != "model-id" ||
		h.ModelProvider != "vendor" || h.WorkType != "development" {
		t.Errorf("display metadata not decoded: %+v", h)
	}
	if o := got[1]; o.Harness != "" || o.Model != "" || o.ModelProvider != "" || o.WorkType != "" {
		t.Errorf("old-daemon handle must decode absent fields as empty: %+v", o)
	}
}

func TestDaemonClient_GetSessions_PreparingWorkspace(t *testing.T) {
	t.Parallel()
	fixture := []DaemonSessionHandle{
		{
			SessionID:    "sess-prep",
			PID:          5151,
			AcceptedAt:   "2026-12-19T14:00:00Z",
			State:        SessionStatePreparingWorkspace,
			StatusReason: SessionStatusReasonPreparingWorkspace,
			WorkspacePrep: &DaemonSessionWorkspacePrepStatus{
				Phase:          "clone",
				Detail:         "Receiving objects: 42%",
				ProgressSeq:    3,
				BytesObserved:  8192,
				StartedAt:      "2026-12-19T14:00:01Z",
				LastProgressAt: "2026-12-19T14:00:05Z",
			},
		},
		{SessionID: "sess-old", State: "running"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/sessions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	}))
	t.Cleanup(srv.Close)

	got, err := NewDaemonClientFromURL(srv.URL).GetSessions()
	if err != nil {
		t.Fatalf("GetSessions: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].State != SessionStatePreparingWorkspace || got[0].StatusReason != SessionStatusReasonPreparingWorkspace {
		t.Fatalf("got[0] state/reason = (%q, %q), want (%q, %q)",
			got[0].State, got[0].StatusReason, SessionStatePreparingWorkspace, SessionStatusReasonPreparingWorkspace)
	}
	if got[0].WorkspacePrep == nil || got[0].WorkspacePrep.Phase != "clone" || got[0].WorkspacePrep.BytesObserved != 8192 {
		t.Fatalf("got[0].WorkspacePrep = %+v, want clone/8192", got[0].WorkspacePrep)
	}
	if got[1].StatusReason != "" || got[1].WorkspacePrep != nil {
		t.Fatalf("old-daemon handle must decode absent prep fields as empty/nil: %+v", got[1])
	}
}
