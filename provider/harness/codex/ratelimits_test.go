package codex

// Behavioural tests for the codex quota-window mappers, ported from the
// upstream codex usage-limits suite (see LICENSE-t3code).

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

const rateLimitsTestCheckedAt = "2026-07-18T10:00:00.000Z"

func readRateLimitsFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/t3code/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

func strPtr(s string) *string { return &s }

func floatPtr(f float64) *float64 { return &f }

func minsPtr(n int) *int { return &n }

func TestRateLimitsToLimits_SessionAndWeekly(t *testing.T) {
	t.Parallel()
	got := RateLimitsToLimits(&RateLimitSnapshot{
		PlanType:  strPtr("plus"),
		Primary:   &RateLimitWindow{UsedPercent: 12, ResetsAt: floatPtr(1784000000), WindowDurationMins: minsPtr(300)},
		Secondary: &RateLimitWindow{UsedPercent: 47, ResetsAt: floatPtr(1784500000), WindowDurationMins: minsPtr(10080)},
	}, nil, nil, rateLimitsTestCheckedAt)
	if len(got.Windows) != 2 {
		t.Fatalf("got %d windows, want 2: %+v", len(got.Windows), got.Windows)
	}
	primary := got.Windows[0]
	if primary.ID != "primary" || primary.Kind != "session" || primary.Label != "Session" || primary.UsedPercent != 12 {
		t.Errorf("primary = %+v, want session/12", primary)
	}
	if primary.WindowDurationMins == nil || *primary.WindowDurationMins != 300 {
		t.Errorf("primary duration = %v, want 300", primary.WindowDurationMins)
	}
	if primary.ResetsAt == "" {
		t.Error("primary carries no reset time")
	}
	secondary := got.Windows[1]
	if secondary.ID != "secondary" || secondary.Kind != "weekly" || secondary.UsedPercent != 47 {
		t.Errorf("secondary = %+v, want weekly/47", secondary)
	}
	if secondary.WindowDurationMins == nil || *secondary.WindowDurationMins != 10080 {
		t.Errorf("secondary duration = %v, want 10080", secondary.WindowDurationMins)
	}
}

// A duration-less primary on a monthly plan must map to monthly — this
// goes RED if the 5-hour session fallback is hardcoded.
func TestRateLimitsToLimits_MonthlyPlanDurationlessPrimary(t *testing.T) {
	t.Parallel()
	for _, plan := range []string{"free", "go"} {
		got := RateLimitsToLimits(&RateLimitSnapshot{
			PlanType: strPtr(plan),
			Primary:  &RateLimitWindow{UsedPercent: 80},
		}, nil, nil, rateLimitsTestCheckedAt)
		if len(got.Windows) != 1 {
			t.Fatalf("plan %s: got %d windows, want 1", plan, len(got.Windows))
		}
		w := got.Windows[0]
		if w.Kind != "monthly" || w.Label != "Monthly" {
			t.Errorf("plan %s: kind = %q/%q, want monthly/Monthly", plan, w.Kind, w.Label)
		}
		if w.WindowDurationMins == nil || *w.WindowDurationMins != 43200 {
			t.Errorf("plan %s: duration = %v, want 43200", plan, w.WindowDurationMins)
		}
	}
}

// The recorded studio read: a promax primary with a 10,080-minute
// window classifies as weekly at about 1% used. The snapshot comes
// from the recorded read fixture under testdata/t3code.
func TestRateLimitsToLimits_PromaxWeeklyPrimary(t *testing.T) {
	t.Parallel()
	raw := readRateLimitsFixture(t, "promax_rate_limits_read.json")
	var resp rateLimitsReadResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	got := RateLimitsToLimits(resp.RateLimits, resp.RateLimitsByLimitID, resp.ResetCredits, "2026-10-06T12:00:00.000Z")
	if len(got.Windows) != 2 {
		t.Fatalf("got %d windows, want 2", len(got.Windows))
	}
	primary := got.Windows[0]
	if primary.ID != "primary" || primary.Kind != "weekly" {
		t.Errorf("primary = %+v, want id primary kind weekly", primary)
	}
	if primary.WindowDurationMins == nil || *primary.WindowDurationMins != 10080 {
		t.Errorf("primary duration = %v, want 10080", primary.WindowDurationMins)
	}
	if primary.UsedPercent != 1 {
		t.Errorf("UsedPercent = %v, want 1", primary.UsedPercent)
	}
	if !strings.HasPrefix(primary.ResetsAt, "2026-10-10") {
		t.Errorf("ResetsAt = %q, want the 2026-10-10 reset", primary.ResetsAt)
	}
}

func TestRateLimitsToLimits_PromaxWeeklyPrimaryInline(t *testing.T) {
	t.Parallel()
	got := RateLimitsToLimits(&RateLimitSnapshot{
		LimitID:   strPtr("codex"),
		PlanType:  strPtr("promax"),
		Primary:   &RateLimitWindow{UsedPercent: 1, ResetsAt: floatPtr(1791646860), WindowDurationMins: minsPtr(10080)},
		Secondary: &RateLimitWindow{UsedPercent: 1, ResetsAt: floatPtr(1791646860), WindowDurationMins: minsPtr(10080)},
	}, nil, nil, "2026-10-06T12:00:00.000Z")
	if len(got.Windows) != 2 {
		t.Fatalf("got %d windows, want 2", len(got.Windows))
	}
	primary := got.Windows[0]
	if primary.ID != "primary" || primary.Kind != "weekly" {
		t.Errorf("primary = %+v, want id primary kind weekly", primary)
	}
	if primary.WindowDurationMins == nil || *primary.WindowDurationMins != 10080 {
		t.Errorf("primary duration = %v, want 10080", primary.WindowDurationMins)
	}
	if primary.UsedPercent != 1 {
		t.Errorf("UsedPercent = %v, want 1", primary.UsedPercent)
	}
	if !strings.HasPrefix(primary.ResetsAt, "2026-10-10") {
		t.Errorf("ResetsAt = %q, want the 2026-10-10 reset", primary.ResetsAt)
	}
}

func TestRateLimitsToLimits_SelectsMainAllowance(t *testing.T) {
	t.Parallel()
	spark := &RateLimitSnapshot{
		LimitID:   strPtr("spark"),
		Primary:   &RateLimitWindow{UsedPercent: 0, WindowDurationMins: minsPtr(300)},
		Secondary: &RateLimitWindow{UsedPercent: 90, WindowDurationMins: minsPtr(10080)},
	}
	got := RateLimitsToLimits(spark, map[string]*RateLimitSnapshot{
		"spark": spark,
		"codex": {Secondary: &RateLimitWindow{UsedPercent: 42, WindowDurationMins: minsPtr(10080)}},
	}, nil, rateLimitsTestCheckedAt)
	if len(got.Windows) != 1 || got.Windows[0].ID != "secondary" || got.Windows[0].UsedPercent != 42 {
		t.Errorf("windows = %+v, want the main secondary at 42", got.Windows)
	}
	legacy := RateLimitsToLimits(&RateLimitSnapshot{
		LimitID:   strPtr("spark"),
		Secondary: &RateLimitWindow{UsedPercent: 90},
	}, nil, nil, rateLimitsTestCheckedAt)
	if len(legacy.Windows) != 0 {
		t.Errorf("model-specific legacy snapshot produced %+v, want no rows", legacy.Windows)
	}
}

func TestRateLimitsToUpdate_SparkNeverOverwrites(t *testing.T) {
	t.Parallel()
	// The recorded model-specific notification must not produce rows.
	raw := readRateLimitsFixture(t, "spark_rate_limits_updated.json")
	var params rateLimitsUpdatedParams
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	if got := RateLimitsToUpdate(params.RateLimits, rateLimitsTestCheckedAt); got != nil {
		t.Errorf("recorded Spark notification produced %+v, want nil", got)
	}
	spark := &RateLimitSnapshot{
		LimitID:   strPtr("spark"),
		Primary:   &RateLimitWindow{UsedPercent: 0, WindowDurationMins: minsPtr(300)},
		Secondary: &RateLimitWindow{UsedPercent: 90, WindowDurationMins: minsPtr(10080)},
	}
	if got := RateLimitsToUpdate(spark, rateLimitsTestCheckedAt); got != nil {
		t.Errorf("Spark update produced %+v, want nil", got)
	}
	main := RateLimitsToUpdate(&RateLimitSnapshot{
		LimitID:   strPtr("codex"),
		Secondary: &RateLimitWindow{UsedPercent: 42, WindowDurationMins: minsPtr(10080)},
	}, rateLimitsTestCheckedAt)
	if main == nil || len(main.Windows) != 1 || main.Windows[0].UsedPercent != 42 {
		t.Errorf("main update = %+v, want the secondary at 42", main)
	}
	if got := RateLimitsToUpdate(&RateLimitSnapshot{PlanType: strPtr("plus")}, rateLimitsTestCheckedAt); got != nil {
		t.Errorf("windowless update produced %+v, want nil", got)
	}
}

func TestMergeRateLimits_PartialUpdateKeepsWindows(t *testing.T) {
	t.Parallel()
	merged := MergeRateLimits(&RateLimitSnapshot{
		LimitID:  strPtr("codex"),
		PlanType: strPtr("business"),
		Primary:  &RateLimitWindow{UsedPercent: 100, ResetsAt: floatPtr(1800000000), WindowDurationMins: minsPtr(300)},
	}, &RateLimitSnapshot{RateLimitReachedType: strPtr("rate_limit_reached")})
	if merged == nil || merged.Primary == nil || merged.Primary.UsedPercent != 100 {
		t.Fatalf("merged = %+v, want the primary window kept", merged)
	}
	if merged.RateLimitReachedType == nil || *merged.RateLimitReachedType != "rate_limit_reached" {
		t.Errorf("merged reached type = %v, want the update applied", merged.RateLimitReachedType)
	}
	main := &RateLimitSnapshot{
		LimitID: strPtr("codex"),
		Primary: &RateLimitWindow{UsedPercent: 100, ResetsAt: floatPtr(1800000000), WindowDurationMins: minsPtr(300)},
	}
	if got := MergeRateLimits(main, &RateLimitSnapshot{
		LimitID: strPtr("spark"),
		Primary: &RateLimitWindow{UsedPercent: 3, WindowDurationMins: minsPtr(300)},
	}); got != main {
		t.Error("model-specific snapshot replaced the main allowance; want it kept")
	}
}

func TestResetCreditsToContract(t *testing.T) {
	t.Parallel()
	got := ResetCreditsToContract(&ResetCreditsSummary{
		AvailableCount: 2,
		Credits: []ResetCreditEntry{
			{Status: "available", ExpiresAt: floatPtr(1784500000)},
			{Status: "redeemed", ExpiresAt: floatPtr(1700000000)},
			{Status: "available", ExpiresAt: floatPtr(1784000000)},
		},
	})
	if got == nil || got.AvailableCount != 2 {
		t.Fatalf("credits = %+v, want count 2", got)
	}
	if got.NextExpiresAt == "" {
		t.Error("credits carry no expiry; want the soonest available credit")
	}
	if plain := ResetCreditsToContract(&ResetCreditsSummary{AvailableCount: 0}); plain == nil || plain.AvailableCount != 0 {
		t.Errorf("empty credits = %+v, want count 0", plain)
	}
	if ResetCreditsToContract(nil) != nil {
		t.Error("nil summary should map to nil")
	}
	limits := RateLimitsToLimits(
		&RateLimitSnapshot{Primary: &RateLimitWindow{UsedPercent: 5, WindowDurationMins: minsPtr(300)}},
		nil, &ResetCreditsSummary{AvailableCount: 1}, rateLimitsTestCheckedAt)
	if limits.ResetCredits == nil || limits.ResetCredits.AvailableCount != 1 {
		t.Errorf("limits credits = %+v, want count 1 riding along", limits.ResetCredits)
	}
}

func TestRateLimitsFailureMessage(t *testing.T) {
	t.Parallel()
	rpc := RateLimitsFailureMessage(&RPCError{Method: "account/rateLimits/read", Code: -32603, Message: "boom"})
	if !strings.Contains(rpc, "-32603") || strings.Contains(rpc, "boom") {
		t.Errorf("RPC failure message = %q, want the code and nothing else", rpc)
	}
	if got := RateLimitsFailureMessage(nil); got == "" {
		t.Error("nil error should still render a message")
	}
}

func TestRateLimitsProbe_AllowInterval(t *testing.T) {
	t.Parallel()
	p := NewRateLimitsProbe()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	if !p.Allow(base) {
		t.Fatal("first probe must be allowed")
	}
	p.mark(base)
	if p.Allow(base.Add(4 * time.Minute)) {
		t.Error("probe inside the 5-minute interval must be refused")
	}
	if !p.Allow(base.Add(5 * time.Minute)) {
		t.Error("probe at the 5-minute mark must be allowed")
	}
}

// A failed probe keeps the last good windows: the probe itself
// reports probeFailed, and the shared resolve rule keeps publishing.
func TestRateLimitsProbe_FailedProbeKeepsLastWindows(t *testing.T) {
	t.Parallel()
	p := NewRateLimitsProbe()
	probed := p.ReadProbe(context.Background(), nil)
	if probed.Unavailable == nil || probed.Unavailable.Reason != agent.UsageUnavailableProbeFailed {
		t.Fatalf("nil-client probe = %+v, want probeFailed", probed.Unavailable)
	}
	published := RateLimitsToLimits(&RateLimitSnapshot{
		Primary: &RateLimitWindow{UsedPercent: 12, WindowDurationMins: minsPtr(300)},
	}, nil, nil, rateLimitsTestCheckedAt)
	if got := agent.ResolveUsageLimitsAfterProbe(&published, &probed); got != &published {
		t.Errorf("resolved = %+v, want the last good windows kept", got)
	}
}

func TestRateLimitsProbe_ReadAgainstFakeServer(t *testing.T) {
	t.Parallel()
	fake := newFakeStdio()
	defer fake.close()
	client := NewClient(fake.clientWriter, fake.serverReader)
	defer client.Stop(nil)

	go func() {
		req := fake.readClientLine(t)
		if req == nil {
			return
		}
		if req["method"] != "account/rateLimits/read" {
			return
		}
		id, _ := req["id"].(float64)
		fake.writeServerLine(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      int(id),
			"result": map[string]any{
				"rateLimits": map[string]any{
					"limitId":  "codex",
					"planType": "promax",
					"primary": map[string]any{
						"usedPercent":        1,
						"resetsAt":           1791562860,
						"windowDurationMins": 10080,
					},
				},
			},
		})
	}()

	p := NewRateLimitsProbe()
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	probed := p.ReadProbe(ctx, client)
	if probed.Unavailable != nil {
		t.Fatalf("probe = %+v, want windows", probed.Unavailable)
	}
	if len(probed.Windows) != 1 || probed.Windows[0].Kind != agent.UsageWindowWeekly {
		t.Fatalf("windows = %+v, want one weekly row", probed.Windows)
	}
}

// TestRequestRateLimits_UsesTheTimeLeft: the read of a probe that owns its
// app-server waits as long as the attempt has time left, and has a limit of
// its own only when the attempt has none.
func TestRequestRateLimits_UsesTheTimeLeft(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		attempt, answerAfter, wantAfter time.Duration
		answered                        bool
	}{
		"slow answer in time":  {attempt: 10 * time.Second, answerAfter: 9 * time.Second, wantAfter: 9 * time.Second, answered: true},
		"answer after the end": {attempt: 10 * time.Second, answerAfter: 11 * time.Second, wantAfter: 10 * time.Second},
		"no deadline":          {answerAfter: 11 * time.Second, wantAfter: RateLimitsProbeTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := newFakeStdio()
				client := NewClient(fake.clientWriter, fake.serverReader)
				ctx, cancel := t.Context(), context.CancelFunc(func() {})
				if tc.attempt > 0 {
					ctx, cancel = context.WithTimeout(ctx, tc.attempt)
				}
				defer cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					req := fake.readClientLine(t)
					id, _ := req["id"].(float64)
					time.Sleep(tc.answerAfter)
					fake.writeServerLine(t, map[string]any{"jsonrpc": "2.0", "id": int(id), "result": map[string]any{}})
				}()
				start := time.Now()
				_, err := requestRateLimits(ctx, client)
				if (err == nil) != tc.answered || time.Since(start) != tc.wantAfter {
					t.Errorf("read ended after %v with %v, want answered %v after %v", time.Since(start), err, tc.answered, tc.wantAfter)
				}
				<-done
				client.Stop(nil)
				fake.close()
			})
		})
	}
}

func TestSubscribeRateLimits_PartialUpdateMerges(t *testing.T) {
	t.Parallel()
	fake := newFakeStdio()
	defer fake.close()
	client := NewClient(fake.clientWriter, fake.serverReader)
	defer client.Stop(nil)

	updated := make(chan struct{}, 4)
	var mu sync.Mutex
	var last agent.UsageLimits
	unsub := SubscribeRateLimits(client, func(limits agent.UsageLimits) {
		mu.Lock()
		last = limits
		mu.Unlock()
		updated <- struct{}{}
	})
	defer unsub()

	emitRateLimits := func(snapshot *RateLimitSnapshot) {
		t.Helper()
		params, err := json.Marshal(rateLimitsUpdatedParams{RateLimits: snapshot})
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		fake.writeServerLine(t, map[string]any{
			"jsonrpc": "2.0",
			"method":  "account/rateLimits/updated",
			"params":  json.RawMessage(params),
		})
	}

	// Full snapshot first: both rows publish.
	emitRateLimits(&RateLimitSnapshot{
		PlanType:  strPtr("plus"),
		Primary:   &RateLimitWindow{UsedPercent: 12, WindowDurationMins: minsPtr(300)},
		Secondary: &RateLimitWindow{UsedPercent: 47, WindowDurationMins: minsPtr(10080)},
	})
	select {
	case <-updated:
	case <-time.After(testlimit.Hang):
		t.Fatal("timed out waiting for the first quota update")
	}

	// Partial update naming only the secondary: the primary survives.
	emitRateLimits(&RateLimitSnapshot{
		Secondary: &RateLimitWindow{UsedPercent: 51, WindowDurationMins: minsPtr(10080)},
	})
	select {
	case <-updated:
	case <-time.After(testlimit.Hang):
		t.Fatal("timed out waiting for the partial quota update")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(last.Windows) != 2 {
		t.Fatalf("windows = %+v, want both rows after a partial update", last.Windows)
	}
	byID := map[string]agent.UsageWindow{}
	for _, w := range last.Windows {
		byID[w.ID] = w
	}
	if byID["primary"].UsedPercent != 12 {
		t.Errorf("primary = %+v, want the earlier 12 kept", byID["primary"])
	}
	if byID["secondary"].UsedPercent != 51 {
		t.Errorf("secondary = %+v, want the updated 51", byID["secondary"])
	}

	// A model-specific notification never touches the rows.
	emitRateLimits(&RateLimitSnapshot{
		LimitID:   strPtr("spark"),
		Secondary: &RateLimitWindow{UsedPercent: 90, WindowDurationMins: minsPtr(10080)},
	})
	select {
	case <-updated:
		t.Fatal("model-specific notification must not publish")
	case <-time.After(200 * time.Millisecond):
	}
}

// Only the app-server's own login refusal is a login verdict. A read that
// never reached it (no running harness, a cancelled or timed-out request,
// a stopped client), or that it answered with an error about something
// else (a failed backend fetch, an unknown method), carries none, so the
// daemon reports no check for it.
func TestRateLimitsProbe_OnlyAnAppServerRefusalIsAnswered(t *testing.T) {
	t.Parallel()
	answer := func(code int, message string) func(t *testing.T) (*Client, func()) {
		return func(t *testing.T) (*Client, func()) {
			t.Helper()
			fake := newFakeStdio()
			client := NewClient(fake.clientWriter, fake.serverReader)
			go func() {
				req := fake.readClientLine(t)
				if req == nil {
					return
				}
				id, _ := req["id"].(float64)
				fake.writeServerLine(t, map[string]any{
					"jsonrpc": "2.0",
					"id":      int(id),
					"error":   map[string]any{"code": code, "message": message},
				})
			}()
			return client, func() { client.Stop(nil); fake.close() }
		}
	}
	refusal := answer(-32600, "codex account authentication required to read rate limits")
	// The app-server's backend fetch failed (here: unreachable). The
	// app-server answered, but not about the login.
	backendDown := answer(-32603, "failed to fetch codex rate limits: error sending request for url")
	// An older build that does not know the method.
	unknownMethod := answer(-32601, "Method not found")
	stopped := func(t *testing.T) (*Client, func()) {
		t.Helper()
		fake := newFakeStdio()
		client := NewClient(fake.clientWriter, fake.serverReader)
		go func() {
			if fake.readClientLine(t) != nil {
				client.Stop(nil)
			}
		}()
		return client, func() { client.Stop(nil); fake.close() }
	}
	cancelled := func(t *testing.T) (*Client, func()) {
		t.Helper()
		fake := newFakeStdio()
		client := NewClient(fake.clientWriter, fake.serverReader)
		go func() { _ = fake.readClientLine(t) }()
		return client, func() { client.Stop(nil); fake.close() }
	}

	tests := []struct {
		name         string
		client       func(t *testing.T) (*Client, func())
		cancelFirst  bool
		wantAnswered bool
	}{
		{name: "no running harness", client: nil, wantAnswered: false},
		{name: "app-server refuses the read", client: refusal, wantAnswered: true},
		{name: "app-server could not fetch from its backend", client: backendDown, wantAnswered: false},
		{name: "app-server does not know the method", client: unknownMethod, wantAnswered: false},
		{name: "client stopped mid-read", client: stopped, wantAnswered: false},
		{name: "request cancelled before an answer", client: cancelled, cancelFirst: true, wantAnswered: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var client *Client
			if tt.client != nil {
				c, cleanup := tt.client(t)
				t.Cleanup(cleanup)
				client = c
			}
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			if tt.cancelFirst {
				cancel()
			}
			probed := NewRateLimitsProbe().ReadProbe(ctx, client)
			if probed.Unavailable == nil || probed.Unavailable.Reason != agent.UsageUnavailableProbeFailed {
				t.Fatalf("probe = %+v, want probeFailed", probed.Unavailable)
			}
			if probed.Unavailable.Answered != tt.wantAnswered {
				t.Fatalf("Answered = %v, want %v (%s)", probed.Unavailable.Answered, tt.wantAnswered, probed.Unavailable.Message)
			}
		})
	}
}

// Concurrent subscriptions must not race on the client's fall-through
// handler (run with -race).
func TestSubscribeRateLimits_ConcurrentSubscribe(t *testing.T) {
	t.Parallel()
	fake := newFakeStdio()
	defer fake.close()
	client := NewClient(fake.clientWriter, fake.serverReader)
	defer client.Stop(nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			SubscribeRateLimits(client, nil)()
		}()
	}
	wg.Wait()
}

// Unsubscribing an earlier subscription must not drop a later one, and
// the earlier one must stop delivering.
func TestSubscribeRateLimits_UnsubscribeKeepsLaterSubscriber(t *testing.T) {
	t.Parallel()
	fake := newFakeStdio()
	defer fake.close()
	client := NewClient(fake.clientWriter, fake.serverReader)
	defer client.Stop(nil)
	gotA := make(chan struct{}, 4)
	gotB := make(chan struct{}, 4)
	unsubA := SubscribeRateLimits(client, func(agent.UsageLimits) { gotA <- struct{}{} })
	unsubB := SubscribeRateLimits(client, func(agent.UsageLimits) { gotB <- struct{}{} })
	defer unsubB()
	unsubA()
	params, err := json.Marshal(rateLimitsUpdatedParams{RateLimits: &RateLimitSnapshot{Primary: &RateLimitWindow{UsedPercent: 5, WindowDurationMins: minsPtr(300)}}})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	fake.writeServerLine(t, map[string]any{"jsonrpc": "2.0", "method": "account/rateLimits/updated", "params": json.RawMessage(params)})
	select {
	case <-gotB:
	case <-time.After(testlimit.Hang):
		t.Fatal("unsubscribing the earlier subscription dropped the later one")
	}
	select {
	case <-gotA:
		t.Fatal("an unsubscribed subscription still delivered")
	case <-time.After(200 * time.Millisecond):
	}
}

// A partial notification that omits planType keeps the plan an earlier
// notification named: a free-plan window stays monthly.
func TestSubscribeRateLimits_PartialNotificationKeepsPlan(t *testing.T) {
	t.Parallel()
	fake := newFakeStdio()
	defer fake.close()
	client := NewClient(fake.clientWriter, fake.serverReader)
	defer client.Stop(nil)
	updates := make(chan agent.UsageLimits, 4)
	unsub := SubscribeRateLimits(client, func(l agent.UsageLimits) { updates <- l })
	defer unsub()
	emit := func(s *RateLimitSnapshot) {
		t.Helper()
		params, err := json.Marshal(rateLimitsUpdatedParams{RateLimits: s})
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		fake.writeServerLine(t, map[string]any{"jsonrpc": "2.0", "method": "account/rateLimits/updated", "params": json.RawMessage(params)})
	}
	wait := func() agent.UsageLimits {
		t.Helper()
		select {
		case l := <-updates:
			return l
		case <-time.After(testlimit.Hang):
			t.Fatal("timed out waiting for a quota update")
		}
		return agent.UsageLimits{}
	}
	emit(&RateLimitSnapshot{PlanType: strPtr("free"), Primary: &RateLimitWindow{UsedPercent: 80}})
	_ = wait()
	emit(&RateLimitSnapshot{Primary: &RateLimitWindow{UsedPercent: 85}})
	got := wait()
	if len(got.Windows) != 1 || got.Windows[0].Kind != agent.UsageWindowMonthly || got.Windows[0].UsedPercent != 85 {
		t.Fatalf("windows = %+v, want the monthly window at 85", got.Windows)
	}
}

// TestAUsedUpQuotaNamesItsReset: the turn that Codex refuses for the account's
// quota carries the time from which the account can be used again.
func TestAUsedUpQuotaNamesItsReset(t *testing.T) {
	soon, later := time.Now().Add(time.Hour).Unix(), time.Now().Add(72*time.Hour).Unix()
	window := func(used int, resetsAt int64) map[string]any {
		return map[string]any{"usedPercent": used, "resetsAt": resetsAt}
	}
	for _, tc := range []struct {
		name    string
		updates []map[string]any
		cause   string
		reset   int64 // 0: none.
	}{
		{"one window", []map[string]any{{"primary": window(100, soon), "secondary": window(40, later)}}, usageLimitExceeded, soon},
		{"both windows", []map[string]any{{"primary": window(100, soon), "secondary": window(100, later)}}, usageLimitExceeded, later},
		{"windows in two updates", []map[string]any{{"secondary": window(100, later)}, {"primary": window(100, soon)}}, usageLimitExceeded, later},
		{"no window reported", nil, usageLimitExceeded, 0},
		{"no window used up", []map[string]any{{"primary": window(99, soon)}}, usageLimitExceeded, 0},
		{"no reset time", []map[string]any{{"primary": window(100, soon), "secondary": map[string]any{"usedPercent": 100}}}, usageLimitExceeded, 0},
		{"reset time in the past", []map[string]any{{"primary": window(100, time.Now().Add(-time.Hour).Unix())}}, usageLimitExceeded, 0},
		{"a limit of one model", []map[string]any{{"limitId": "one-model", "primary": window(100, soon)}}, usageLimitExceeded, 0},
		{"another cause", []map[string]any{{"primary": window(100, soon)}}, "serverOverloaded", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &mapperState{}
			for _, update := range tc.updates {
				params, _ := json.Marshal(map[string]any{"rateLimits": update})
				mapNotification("account/rateLimits/updated", params, state, nil)
			}
			params, _ := json.Marshal(map[string]any{"turn": map[string]any{
				"id": "t1", "status": "failed", "error": map[string]any{"message": "You've hit your usage limit.", "codexErrorInfo": tc.cause},
			}})
			events := mapNotification("turn/completed", params, state, nil)
			result, ok := events[len(events)-1].(agent.ResultEvent)
			if !ok {
				t.Fatalf("events = %+v", events)
			}
			if tc.reset < 0 {
				if result.Upstream != nil {
					t.Fatalf("upstream = %+v, want none", result.Upstream)
				}
				return
			}
			want := agent.UpstreamError{HTTPStatus: 429, ProviderCode: usageLimitExceeded, ProviderMessage: "You've hit your usage limit."}
			if tc.reset > 0 {
				want.ResetAt = time.Unix(tc.reset, 0).UTC().Format(time.RFC3339)
			}
			if result.Upstream == nil || *result.Upstream != want {
				t.Fatalf("upstream = %+v, want %+v", result.Upstream, want)
			}
		})
	}
}
