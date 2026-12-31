package afcli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/spf13/cobra"
)

func TestFollowupFlags(t *testing.T) {
	r := &stubSessionResumeClient{resp: &afclient.SessionResumeResponse{CredentialSource: "runner"}}
	d := &fakeSessionDiagnoseClient{resp: &afclient.ConversationDiagnoseResponse{EligibleNative: true, CurrentIdentity: afclient.ConversationDiagnosticIdentity{Status: "pending"}}}
	resume := newSessionResumeCmd(func(afclient.DaemonConfig) sessionResumeDoer { return r })
	diag := newSessionDiagnoseCmdWithFactory(func(afclient.DaemonConfig) sessionDiagnoseDaemonClient { return d }, func() string { return "" })
	for _, cmd := range []*cobra.Command{resume, diag} {
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"pred", "--interactive", "--platform-gateway", "--endpoint-bound", "--require-same-account"})
		if err := cmd.Execute(); err != nil {
			t.Error(err)
		}
		if !strings.Contains(out.String(), "pending") {
			t.Error("missing runner decision")
		}
	}
	if !r.gotReq.Interactive || !r.gotReq.PlatformGateway || !r.gotReq.EndpointBound || !r.gotReq.RequireSameAccount || !d.gotOpts.Interactive || !d.gotOpts.PlatformGateway || !d.gotOpts.EndpointBound || !d.gotOpts.RequireSameAccount {
		t.Fatal("launch inputs lost")
	}
}

func TestFollowupRunBoundary(t *testing.T) {
	now := time.Now()
	work, err := detailToQueuedWork(&daemon.SessionDetail{SessionID: "example", RunPublishedAt: now})
	if err != nil || !work.RunPublishedAt.Equal(now) {
		t.Fatal("runner lost publication time")
	}
}
