package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

func TestConversationCapturePrefersPrivateLoginToLaunchReceipt(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	d.sessionDetails.Set(&SessionDetail{SessionID: "private"})
	srv := newQuotaTestServer(t, d)
	store := d.conversationStore()
	c := codexConversationFixture(t)
	if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{
		SessionID: "private", Harness: c.Harness, Credential: c.Credential, LaunchedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	c.Credential = conversation.Credential{}
	auth := []byte(`{"tokens":{"account_id":"acct-private"}}`)
	if err := os.WriteFile(filepath.Join(c.StatePath, "auth.json"), auth, 0o600); err != nil {
		t.Fatal(err)
	}
	want := conversation.AccountCredential(c.Harness, auth)
	resp, body := postJSON(t, srv.URL+"/api/daemon/sessions/private/conversation", c)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("capture status %d: %s", resp.StatusCode, body)
	}
	rec, ok, err := store.Get("private")
	if err != nil || !ok || !want.Known() || rec.Credential != want {
		t.Fatalf("capture credential = %v, found = %v, err = %v, want %v", rec.Credential, ok, err, want)
	}
}
