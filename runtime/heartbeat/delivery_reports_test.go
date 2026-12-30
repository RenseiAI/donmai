package heartbeat_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/heartbeat"
)

// reportServer records the delivery reports of each heartbeat and refuses, with
// a conflict, every heartbeat that carries one for a delivery in refused.
type reportServer struct {
	mu      sync.Mutex
	refused map[string]bool
	offers  []string // Offered one per accepted heartbeat, in order.
	lists   bool     // The server knows the list, and offers everything in it.
	expired []string // Named as expired in every answer.
	asked   []int    // maxInjects of each heartbeat.
	begun   []string // startedInjects of each heartbeat.
	reports []string // Of accepted heartbeats, in order.
	beats   int
}

func (s *reportServer) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Acked string                         `json:"ackedInject"`
		Acks  []string                       `json:"ackedInjects"`
		Max   int                            `json:"maxInjects"`
		Dead  []heartbeat.DeadLetteredInject `json:"deadLetteredInjects"`
		Begun []string                       `json:"startedInjects"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beats++
	s.asked, s.begun = append(s.asked, body.Max), append(s.begun, strings.Join(body.Begun, " "))
	var reports []string
	if body.Acked != "" {
		body.Acks = append(body.Acks, body.Acked)
	}
	conflict := false
	for _, id := range body.Acks {
		conflict = conflict || s.refused[id]
		reports = append(reports, "ack "+id)
	}
	for _, d := range body.Dead {
		conflict = conflict || s.refused[d.DeliveryID]
		reports = append(reports, "dead "+d.DeliveryID)
	}
	if conflict {
		w.WriteHeader(http.StatusConflict)
		return
	}
	s.reports = append(s.reports, reports...)
	answer := map[string]any{"refreshed": true}
	if s.lists && body.Max > 0 {
		injects := []map[string]string{}
		for _, id := range s.offers {
			injects = append(injects, map[string]string{"deliveryId": id, "text": "text"})
		}
		answer["injects"], answer["expiredInjects"] = injects, s.expired
	} else if len(s.offers) > 0 {
		answer["inject"] = map[string]string{"deliveryId": s.offers[0], "text": "text"}
		s.offers = s.offers[1:]
	}
	_ = json.NewEncoder(w).Encode(answer)
}

func (s *reportServer) got() (reports []string, beats int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reports), s.beats
}

func (s *reportServer) set(offers []string, lists bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offers, s.lists = offers, lists
}

func startReporting(t *testing.T, s *reportServer, cfg heartbeat.Config) *heartbeat.Pulser {
	t.Helper()
	srv := newServer(t, s.serve)
	cfg.SessionID, cfg.WorkerID, cfg.IssueID, cfg.BaseURL, cfg.HTTPClient = "s1", "w1", "i1", srv.URL, srv.Client()
	if cfg.Interval == 0 {
		cfg.Interval = time.Hour
	}
	p, err := heartbeat.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })
	return p
}

// TestEveryAcknowledgementIsSent: a request carries one acknowledgement. Several
// between two heartbeats are sent one after the other, also at the end.
func TestEveryAcknowledgementIsSent(t *testing.T) {
	t.Parallel()
	s := &reportServer{}
	p := startReporting(t, s, heartbeat.Config{})
	for _, id := range []string{"a", "b", "a", "c"} {
		p.AckInject(id)
	}
	p.Sync(t.Context())
	if got, _ := s.got(); !slices.Equal(got, []string{"ack a"}) {
		t.Fatalf("after a refresh: %q", got)
	}
	_ = p.Stop()
	if got, _ := s.got(); !slices.Equal(got, []string{"ack a", "ack b", "ack c"}) {
		t.Fatalf("after the end: %q", got)
	}
}

// TestARefusedReportDoesNotEndTheSession: the server settles a delivery on its
// own, for example when it expires, and refuses a report for it from then on.
// That report is dropped. The others arrive and the session lives.
func TestARefusedReportDoesNotEndTheSession(t *testing.T) {
	t.Parallel()
	for _, atTheEnd := range []bool{false, true} {
		t.Run(fmt.Sprintf("at the end=%v", atTheEnd), func(t *testing.T) {
			t.Parallel()
			s := &reportServer{refused: map[string]bool{"old": true, "older": true}}
			p := startReporting(t, s, heartbeat.Config{})
			p.AckInject("old")
			p.AckInject("new")
			p.DeadLetterInject("older", "wait_limit")
			p.DeadLetterInject("undelivered", "wait_limit")
			if !atTheEnd {
				p.Sync(t.Context())
				p.Sync(t.Context())
				reports, before := s.got()
				if !slices.Contains(reports, "ack new") || !slices.Contains(reports, "dead undelivered") {
					t.Errorf("while the session runs: reports = %q", reports)
				}
				p.Sync(t.Context())
				if _, after := s.got(); after != before+1 {
					t.Errorf("a refused report is still sent: %d requests for one refresh", after-before)
				}
			}
			_ = p.Stop()
			got, _ := s.got()
			slices.Sort(got)
			if got = slices.Compact(got); !slices.Equal(got, []string{"ack new", "dead undelivered"}) {
				t.Errorf("reports = %q", got)
			}
			select {
			case <-p.LostOwnership():
				t.Error("the session counts as lost")
			default:
			}
		})
	}
}

// TestARequestNeverSaysBothAboutADelivery: the acknowledgement wins, whichever
// came first and also when it has been sent.
func TestARequestNeverSaysBothAboutADelivery(t *testing.T) {
	t.Parallel()
	for _, lists := range []bool{true, false} {
		s := &reportServer{lists: lists}
		p := startReporting(t, s, heartbeat.Config{MaxInjects: 5, OnInject: func(heartbeat.InjectPayload) bool { return false }})
		p.AckInject("a")
		p.DeadLetterInject("a", "reason")
		p.DeadLetterInject("b", "reason")
		p.AckInject("b")
		p.Sync(t.Context())
		p.Sync(t.Context())
		p.DeadLetterInject("b", "reason")
		p.Sync(t.Context())
		if got, _ := s.got(); slices.ContainsFunc(got, func(r string) bool { return !strings.HasPrefix(r, "ack ") }) || len(got) < 2 {
			t.Fatalf("lists = %v: reports = %q, want acknowledgements only", lists, got)
		}
	}
}

// TestAStartedMessageIsNamedUntilItIsSettled: the server lets it expire
// otherwise. Switching to single offers does not settle a listed message.
func TestAStartedMessageIsNamedUntilItIsSettled(t *testing.T) {
	t.Parallel()
	s := &reportServer{lists: true, refused: map[string]bool{"c": true}}
	p := startReporting(t, s, heartbeat.Config{MaxInjects: 5, OnInject: func(heartbeat.InjectPayload) bool { return false }})
	for _, id := range []string{"a", "b", "c", "d", "a"} {
		p.InjectStarted(id)
	}
	p.Sync(t.Context())
	p.AckInject("a")
	p.DeadLetterInject("b", "turn_unfinished")
	p.Sync(t.Context())
	p.Sync(t.Context())
	p.AckInject("c") // Refused: once with the others, once alone. Then asked again.
	p.Sync(t.Context())
	s.set(nil, false)
	p.Sync(t.Context())
	p.Sync(t.Context())
	s.mu.Lock()
	defer s.mu.Unlock()
	if want := []string{"", "a b c d", "a b c d", "c d", "c d", "c d", "d", "d", "d"}; !slices.Equal(s.begun, want) {
		t.Fatalf("named as begun = %q, want %q", s.begun, want)
	}
}

// TestAServerMayListItsMessages: a consumer that can hold several messages says
// so. A server that knows this lists them all and takes several
// acknowledgements at once. Another one goes on as before.
func TestAServerMayListItsMessages(t *testing.T) {
	t.Parallel()
	var offered, expired []string
	s := &reportServer{offers: []string{"a", "gone", "b"}, expired: []string{"gone"}, lists: true, refused: map[string]bool{"old": true}}
	p := startReporting(t, s, heartbeat.Config{MaxInjects: 5, OnInjectsExpired: func(ids []string) { expired = ids }, OnInject: func(p heartbeat.InjectPayload) bool {
		offered = append(offered, p.DeliveryID)
		return p.DeliveryID == "a"
	}})
	if !p.InjectsListed() || !slices.Equal(offered, []string{"a", "b"}) || !slices.Equal(expired, s.expired) {
		t.Fatalf("listed = %v, offered = %q, expired = %q", p.InjectsListed(), offered, expired)
	}
	s.set(nil, true)
	p.AckInject("b")
	p.Sync(t.Context())
	if got, beats := s.got(); !slices.Equal(got, []string{"ack a", "ack b"}) || beats != 2 || !p.InjectsListed() {
		t.Fatalf("reports = %q after %d requests, listed = %v; want both in one, and an empty list", got, beats, p.InjectsListed())
	}
	// One refused acknowledgement does not cost the others.
	p.AckInject("old")
	p.AckInject("c")
	p.Sync(t.Context())
	if got, _ := s.got(); !slices.Equal(got, []string{"ack a", "ack b", "ack c"}) {
		t.Fatalf("reports = %q", got)
	}
	// An older server takes over.
	s.set([]string{"d"}, false)
	p.Sync(t.Context())
	if p.InjectsListed() || offered[len(offered)-1] != "d" {
		t.Fatalf("listed = %v, offered = %q", p.InjectsListed(), offered)
	}
	p.AckInject("e")
	_ = p.Stop()
	if got, _ := s.got(); got[len(got)-1] != "ack e" {
		t.Fatalf("reports = %q", got)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asked[0] != 5 || s.asked[len(s.asked)-1] != 0 {
		t.Fatalf("maxInjects = %v, want 5, and none in the last request", s.asked)
	}
}

// TestSyncBringsTheNextMessage: after a delivery the consumer does not wait for
// the next heartbeat.
func TestSyncBringsTheNextMessage(t *testing.T) {
	t.Parallel()
	var offered []string
	s := &reportServer{offers: []string{"a", "b"}}
	p := startReporting(t, s, heartbeat.Config{OnInject: func(p heartbeat.InjectPayload) bool {
		offered = append(offered, p.DeliveryID)
		return false
	}})
	p.Sync(t.Context())
	if !slices.Equal(offered, []string{"a", "b"}) {
		t.Fatalf("offered = %q", offered)
	}
	_ = p.Stop()
	p.Sync(context.Background()) // The loop has ended. This must not wait.
}
