package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// usageArgs is the program's documented usage read, `agy -p "/usage"
// --output-format json`. It is the only use of the program outside a
// session: a slash command that reports quota, not a model turn and not a
// completion. No other flag is ever passed with it.
var usageArgs = []string{"-p", "/usage", "--output-format", "json"}

// DefaultUsageTimeout bounds one usage read when Options.UsageTimeout is
// zero. It matches DefaultStartTimeout: the read starts the program and
// asks its backend for the quota status.
const DefaultUsageTimeout = 60 * time.Second

// maxUsageOutput bounds the report read from the program's standard
// output. A report past it is not one this adapter recognizes.
const maxUsageOutput = 1 << 20

// LoginVerdict is the outcome of a login check.
type LoginVerdict string

// Login verdicts.
const (
	// LoginSignedIn: the usage read answered with a report this adapter
	// recognizes, so the program holds a usable sign-in.
	LoginSignedIn LoginVerdict = "signedIn"
	// LoginNotSignedIn: the program answered with its
	// authentication-required error.
	LoginNotSignedIn LoginVerdict = "notSignedIn"
	// LoginUnknown: anything else. The read did not run, did not finish,
	// was not recognized, or carried a refusal (see UsageReading.Condition),
	// none of which says whether a sign-in exists.
	LoginUnknown LoginVerdict = "unknown"
)

// LoginCheck is what a login check reports: the harness, the verdict and
// when the check ran, and nothing else. No credential, address, path or
// program text is ever part of it.
type LoginCheck struct {
	Harness   string       `json:"harness"`
	Verdict   LoginVerdict `json:"verdict"`
	CheckedAt string       `json:"checkedAt"`
}

// AuthCheck is the shared login-check outcome: OK for signed in, not OK
// for not signed in, and nil for unknown, so an unknown check never
// replaces an earlier verdict.
func (c LoginCheck) AuthCheck() *agent.UsageAuthCheck {
	switch c.Verdict {
	case LoginSignedIn, LoginNotSignedIn:
		return &agent.UsageAuthCheck{Harness: c.Harness, OK: c.Verdict == LoginSignedIn, CheckedAt: c.CheckedAt}
	default:
		return nil
	}
}

// UsageReading is the outcome of one usage read.
type UsageReading struct {
	// Limits holds the usage windows when the report was recognized.
	// Otherwise it is unavailable: agent.UsageUnavailableUnrecognized for
	// a report in no recognized shape, agent.UsageUnavailableProbeFailed
	// for a read that did not run or did not finish, or that carried a
	// condition. Unknown is never zero and never unlimited.
	Limits agent.UsageLimits
	// Condition is the typed condition the program reported instead of
	// usage: sign-in required, or a row of the refusal table. Nil
	// otherwise. It is final; nothing retries it.
	Condition *ConditionError
	// Check is the login verdict this same read implies.
	Check LoginCheck
	// Skipped counts quota buckets of a recognized report that were not
	// mapped: an unknown window name, no remaining fraction, a value out
	// of range, or a bucket the program marks disabled.
	Skipped int
}

// CheckLogin runs one usage read and returns the login verdict it implies.
// It runs the program exactly once, as ReadUsage does.
func (p *Provider) CheckLogin(ctx context.Context, dir string) LoginCheck {
	return p.ReadUsage(ctx, dir).Check
}

// ReadUsage runs the program's documented usage read once, in dir, and
// parses its report.
//
// dir must be an absolute directory the runner owns for this purpose,
// never a session's working tree or any repository checkout: the program
// may read commands and rules from its working directory, and a
// repository could define its own command under the same name.
//
// The read goes through the same path as a session launch: the program
// resolved in New, launched by its absolute path with the name it was
// found under as argv[0], refused when it lies inside dir, and given the
// host sign-in environment (the inherited environment with
// hostSignInStrippedEnv removed; the adapter sets nothing). Its arguments
// are exactly usageArgs. It reads only the program's standard output and
// opens none of the program's files. Standard error is discarded unread.
// Options.UsageTimeout bounds it; at the deadline the program and every
// process it started are killed.
//
// It never retries, never runs on a schedule and never selects a sign-in:
// each call is one run of the program, and how often to call it is the
// caller's decision.
func (p *Provider) ReadUsage(ctx context.Context, dir string) UsageReading {
	at, started := p.now(), time.Now()
	failed := func(reason string) UsageReading {
		p.logger.Info("antigravity: usage read did not finish", "reason", reason, "elapsed", time.Since(started).String())
		return usageFailed(at)
	}
	if ctx == nil {
		return failed("no context")
	}
	if err := ctx.Err(); err != nil {
		return failed("context ended")
	}
	if !filepath.IsAbs(dir) {
		return failed("the working directory is not absolute")
	}
	if err := p.program.checkOutsideWorkspace(dir); err != nil {
		return failed("the program is inside the working directory")
	}
	inherited := os.Environ
	if p.inherited != nil {
		inherited = p.inherited
	}
	env, _, err := childEnv(inherited(), agent.Spec{}, loginHost)
	if err != nil {
		return failed("environment refused")
	}

	rctx, cancel := context.WithTimeout(ctx, p.usageTimeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, p.program.resolved, usageArgs...) //nolint:gosec // G204: the user's installed program, resolved in New; arguments are the fixed usage read.
	cmd.Args[0] = p.program.path
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = nil
	var out boundedOutput
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 200 * time.Millisecond
	configureUsageProcess(cmd)
	runErr := cmd.Run()
	if rctx.Err() != nil {
		return failed("timed out or cancelled")
	}
	var exitErr *exec.ExitError
	switch {
	case errors.Is(runErr, exec.ErrWaitDelay):
		return failed("the program exited but a process it started kept its output open")
	case runErr != nil && !errors.As(runErr, &exitErr):
		return failed("the program did not start")
	}
	reading := usageUnrecognized(at)
	if !out.overflow {
		reading = parseUsageReport(out.Bytes(), runErr == nil, at)
	}
	p.logger.Info("antigravity: usage read", "elapsed", time.Since(started).String(), "exitCode", cmd.ProcessState.ExitCode(),
		"verdict", string(reading.Check.Verdict), "windows", len(reading.Limits.Windows), "skipped", reading.Skipped, "condition", conditionName(reading.Condition))
	return reading
}

func conditionName(c *ConditionError) string {
	if c == nil {
		return ""
	}
	return string(c.Kind)
}

// boundedOutput keeps at most maxUsageOutput bytes and notes overflow.
type boundedOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if room := maxUsageOutput - b.buf.Len(); len(p) > room {
		b.overflow = true
		b.buf.Write(p[:max(room, 0)])
	} else {
		b.buf.Write(p)
	}
	return len(p), nil
}

func (b *boundedOutput) Bytes() []byte { return b.buf.Bytes() }

func check(at time.Time, v LoginVerdict) LoginCheck {
	return LoginCheck{Harness: agent.UsageHarnessAntigravity, Verdict: v, CheckedAt: agent.ISOTime(at)}
}

func usageFailed(at time.Time) UsageReading {
	return UsageReading{
		Limits: agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableProbeFailed, "The program did not finish the usage read."),
		Check:  check(at, LoginUnknown),
	}
}

func usageUnrecognized(at time.Time) UsageReading {
	limits := agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableUnrecognized, "The program's usage report is not in a shape this adapter reads.")
	limits.Unavailable.Answered = true
	return UsageReading{Limits: limits, Check: check(at, LoginUnknown)}
}

func usageCondition(at time.Time, c *ConditionError) UsageReading {
	limits := agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableProbeFailed, c.Instruction)
	verdict := LoginUnknown
	if c.Kind == ConditionSignInRequired {
		// The program answered and refused the sign-in: the read reached
		// it and says the login is missing.
		limits.Unavailable.Answered = true
		verdict = LoginNotSignedIn
	}
	return UsageReading{Limits: limits, Condition: c, Check: check(at, verdict)}
}

// parseUsageReport reads the program's usage report. It accepts exactly
// these shapes and returns unrecognized for anything else:
//
//  1. Command usage: one JSON object (optionally preceded by non-JSON
//     preamble lines such as startup notices), from a run that exited 0,
//     with "status": "SUCCESS" and "command": {"name": "usage", "data":
//     {"groups": [...]}}. Each group carries model-pool buckets with "id",
//     "window" ("weekly", "5h", or "five-hour"), "remaining_fraction" (0
//     to 1), optional "reset_time" (RFC 3339 instant; Unix timestamp <= 0
//     such as 1970-01-01T00:00:00Z means no active reset), optional
//     "reset_in_seconds", and optional "disabled". Each group stays its own
//     quota pool in Limits.Evidence.
//  2. Quota map: one JSON object, from a run that exited 0, with a "quota"
//     object mapping bucket ids ("<model group>-weekly" or
//     "<model group>-five-hour") to bucket objects.
//     In either usage shape, weekly windows are agent.UsageWindowWeekly,
//     five-hour windows agent.UsageWindowSession. A bucket without a
//     remaining fraction in range, with an unknown window name, with a
//     reset that is unreadable, in the past (less resetSkew) or further
//     ahead than the window's own length, or marked disabled is skipped and
//     counted, never read as zero or as unlimited. At least one bucket must
//     map, else the report is unrecognized.
//  3. An error: one JSON object, from any exit status, with an "error"
//     object. The refusal table is applied to its structured fields and to
//     every "message" inside it, where a code or the suspension sentence
//     counts only when it opens the message or follows a short status
//     label; an account refusal there outranks a
//     numeric "code" of -32000 (the program's authentication-required
//     error), which is otherwise sign-in required.
//  4. A provider notice as the whole text output, under the same narrow
//     rule as a session's only message (classifyNotice). Text never
//     decides sign-in.
func parseUsageReport(out []byte, exitedZero bool, at time.Time) UsageReading {
	text := strings.TrimSpace(string(out))
	if text == "" {
		return usageUnrecognized(at)
	}
	var top map[string]json.RawMessage
	if !decodeUsageEnvelope(text, &top) {
		if c := classifyNotice(text); c != nil {
			return usageCondition(at, c)
		}
		return usageUnrecognized(at)
	}
	if raw, ok := top["error"]; ok {
		if c := classifyUsageError(raw); c != nil {
			return usageCondition(at, c)
		}
		return usageUnrecognized(at)
	}
	if !exitedZero {
		return usageUnrecognized(at)
	}
	if raw, ok := top["command"]; ok {
		var status string
		if rawStatus, hasStatus := top["status"]; !hasStatus || json.Unmarshal(rawStatus, &status) != nil || status != "SUCCESS" {
			return usageUnrecognized(at)
		}
		windows, evidence, skipped, recognized := commandGroupWindows(raw, at)
		if !recognized || len(windows) == 0 {
			r := usageUnrecognized(at)
			r.Skipped = skipped
			return r
		}
		limits := agent.MakeUsageLimits(agent.ISOTime(at), windows)
		limits.Evidence = evidence
		return UsageReading{Limits: limits, Check: check(at, LoginSignedIn), Skipped: skipped}
	}
	raw, ok := top["quota"]
	if !ok {
		return usageUnrecognized(at)
	}
	windows, evidence, skipped := quotaWindows(raw, at)
	if len(windows) == 0 {
		r := usageUnrecognized(at)
		r.Skipped = skipped
		return r
	}
	limits := agent.MakeUsageLimits(agent.ISOTime(at), windows)
	limits.Evidence = evidence
	return UsageReading{Limits: limits, Check: check(at, LoginSignedIn), Skipped: skipped}
}

// decodeUsageEnvelope decodes one JSON object from text, tolerating
// leading non-JSON lines (such as a startup deprecation notice) before the
// JSON object. It stops at the first line beginning with '{' so multiple
// JSON objects or trailing non-JSON lines still fail closed.
func decodeUsageEnvelope(text string, v any) bool {
	if strings.HasPrefix(text, "{") {
		return decodeOne(text, v)
	}
	for offset := 0; offset < len(text); {
		nl := strings.IndexByte(text[offset:], '\n')
		var line string
		var next int
		if nl < 0 {
			line = text[offset:]
			next = len(text)
		} else {
			line = text[offset : offset+nl]
			next = offset + nl + 1
		}
		trimmed := strings.TrimLeft(line, " \t\r")
		if strings.HasPrefix(trimmed, "{") {
			start := offset + (len(line) - len(trimmed))
			return decodeOne(text[start:], v)
		}
		offset = next
	}
	return false
}

// decodeOne decodes text as exactly one JSON value.
func decodeOne(text string, v any) bool {
	dec := json.NewDecoder(strings.NewReader(text))
	if dec.Decode(v) != nil {
		return false
	}
	var extra json.RawMessage
	return errors.Is(dec.Decode(&extra), io.EOF)
}

// classifyUsageError reads the report's error object as a protocol
// error, whatever the types of its fields: an account refusal anywhere in
// it first, then a numeric code of -32000 as sign-in required, then any
// other row of the refusal table.
func classifyUsageError(raw json.RawMessage) *ConditionError {
	var e map[string]any
	if json.Unmarshal(raw, &e) != nil {
		return nil
	}
	c := classifyProtocolError("", raw, false)
	if code, ok := e["code"].(float64); ok && code == acp.CodeAuthRequired && !accountRefusal(c) {
		return signInRequired(nil)
	}
	return c
}

// quotaBucketID splits a legacy quota-map bucket id into its model group and window.
var quotaBucketID = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]*)-(weekly|five-hour)$`)

// usageSlugPattern validates a bucket or pool slug.
var usageSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// commandBucketPoolPrefix extracts the pool slug prefix from bucket ids
// such as "gemini-weekly", "gemini-5h", "3p-weekly", or "3p-5h".
var commandBucketPoolPrefix = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]*)-(?:weekly|5h|five-hour)$`)

type quotaWindow struct {
	kind  agent.UsageWindowKind
	label string
	mins  int
}

var quotaWindowNames = map[string]quotaWindow{
	"weekly":    {agent.UsageWindowWeekly, "Weekly", 7 * 24 * 60},
	"five-hour": {agent.UsageWindowSession, "Five-hour", 5 * 60},
}

var commandWindowNames = map[string]quotaWindow{
	"weekly":    {agent.UsageWindowWeekly, "Weekly", 7 * 24 * 60},
	"5h":        {agent.UsageWindowSession, "Five-hour", 5 * 60},
	"five-hour": {agent.UsageWindowSession, "Five-hour", 5 * 60},
}

type usageCommand struct {
	Name string            `json:"name"`
	Data *usageCommandData `json:"data"`
}

type usageCommandData struct {
	Groups []usageCommandGroup `json:"groups"`
}

type usageCommandGroup struct {
	Name    string               `json:"name"`
	Buckets []usageCommandBucket `json:"buckets"`
}

type usageCommandBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         *string  `json:"reset_time"`
	ResetInSeconds    *float64 `json:"reset_in_seconds"`
	Disabled          *bool    `json:"disabled"`
}

func commandGroupWindows(raw json.RawMessage, at time.Time) ([]agent.UsageWindow, []agent.UsageMeterEvidence, int, bool) {
	var cmd usageCommand
	if json.Unmarshal(raw, &cmd) != nil || cmd.Name != "usage" || cmd.Data == nil {
		return nil, nil, 0, false
	}
	var windows []agent.UsageWindow
	var evidence []agent.UsageMeterEvidence
	seen := map[string]bool{}
	skipped := 0
	for _, g := range cmd.Data.Groups {
		for _, b := range g.Buckets {
			w, pool, ok := commandBucketWindow(g.Name, b, at)
			if !ok || seen[w.ID] {
				skipped++
				continue
			}
			seen[w.ID] = true
			windows = append(windows, w)
			var resets *string
			if w.ResetsAt != "" {
				r := w.ResetsAt
				resets = &r
			}
			evidence = append(evidence, agent.UsageMeterEvidence{
				Provider: agent.UsageHarnessAntigravity, Allowance: pool, Window: w.ID,
				Unit: agent.UsageUnitPercent, Used: w.UsedPercent, ResetsAt: resets,
				DurationMins: w.WindowDurationMins, Billing: agent.UsageBillingUnknown,
			})
		}
	}
	return windows, evidence, skipped, true
}

func commandBucketWindow(groupName string, b usageCommandBucket, at time.Time) (agent.UsageWindow, string, bool) {
	id := strings.TrimSpace(b.ID)
	if !usageSlugPattern.MatchString(id) {
		return agent.UsageWindow{}, "", false
	}
	name, ok := commandWindowNames[strings.ToLower(strings.TrimSpace(b.Window))]
	if !ok || b.RemainingFraction == nil {
		return agent.UsageWindow{}, "", false
	}
	f := *b.RemainingFraction
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1 || (b.Disabled != nil && *b.Disabled) {
		return agent.UsageWindow{}, "", false
	}
	pool := commandBucketPool(id, groupName)
	displayGroup := strings.TrimSpace(groupName)
	if displayGroup == "" {
		displayGroup = pool
	}
	mins := name.mins
	w := agent.UsageWindow{
		ID: id, Kind: name.kind, Label: fmt.Sprintf("%s · %s", name.label, displayGroup),
		UsedPercent: agent.ClampPercent((1 - f) * 100), WindowDurationMins: &mins,
	}
	switch {
	case b.ResetTime != nil:
		s := strings.TrimSpace(*b.ResetTime)
		if s != "" {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return agent.UsageWindow{}, "", false
			}
			// An epoch or pre-epoch timestamp (such as 1970-01-01T00:00:00Z
			// for an unused bucket) means the window has no active reset.
			if t.Unix() > 0 {
				if resetInstant(t, at, time.Duration(mins)*time.Minute) == "" {
					return agent.UsageWindow{}, "", false
				}
				w.ResetsAt = agent.ISOTime(t)
			}
		}
	case b.ResetInSeconds != nil:
		s := *b.ResetInSeconds
		if math.IsNaN(s) || math.IsInf(s, 0) || s <= 0 || s > float64(mins*60) {
			return agent.UsageWindow{}, "", false
		}
		w.ResetsAt = agent.ISOTime(at.Add(time.Duration(s * float64(time.Second))))
	}
	return w, pool, true
}

func commandBucketPool(id, groupName string) string {
	if m := commandBucketPoolPrefix.FindStringSubmatch(id); m != nil {
		return m[1]
	}
	if slug := slugifyPool(groupName); slug != "" {
		return slug
	}
	return id
}

func slugifyPool(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_':
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		default:
			dash = true
		}
	}
	s := strings.Trim(b.String(), "._-")
	if len(s) > 128 {
		s = s[:128]
	}
	if !usageSlugPattern.MatchString(s) {
		return ""
	}
	return s
}

type quotaBucket struct {
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         *string  `json:"reset_time"`
	ResetInSeconds    *float64 `json:"reset_in_seconds"`
	Disabled          *bool    `json:"disabled"`
}

func quotaWindows(raw json.RawMessage, at time.Time) ([]agent.UsageWindow, []agent.UsageMeterEvidence, int) {
	var buckets map[string]json.RawMessage
	if json.Unmarshal(raw, &buckets) != nil {
		return nil, nil, 0
	}
	ids := make([]string, 0, len(buckets))
	for id := range buckets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var windows []agent.UsageWindow
	var evidence []agent.UsageMeterEvidence
	skipped := 0
	for _, id := range ids {
		body := buckets[id]
		w, group, ok := quotaWindowFor(id, body, at)
		if !ok {
			skipped++
			continue
		}
		windows = append(windows, w)
		var resets *string
		if w.ResetsAt != "" {
			r := w.ResetsAt
			resets = &r
		}
		evidence = append(evidence, agent.UsageMeterEvidence{
			Provider: agent.UsageHarnessAntigravity, Allowance: group, Window: id,
			Unit: agent.UsageUnitPercent, Used: w.UsedPercent, ResetsAt: resets,
			DurationMins: w.WindowDurationMins, Billing: agent.UsageBillingUnknown,
		})
	}
	return windows, evidence, skipped
}

func quotaWindowFor(id string, body json.RawMessage, at time.Time) (agent.UsageWindow, string, bool) {
	m := quotaBucketID.FindStringSubmatch(id)
	if m == nil {
		return agent.UsageWindow{}, "", false
	}
	group, name := m[1], quotaWindowNames[m[2]]
	var b quotaBucket
	if json.Unmarshal(body, &b) != nil || b.RemainingFraction == nil {
		return agent.UsageWindow{}, "", false
	}
	f := *b.RemainingFraction
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1 || (b.Disabled != nil && *b.Disabled) {
		return agent.UsageWindow{}, "", false
	}
	mins := name.mins
	w := agent.UsageWindow{
		ID: id, Kind: name.kind, Label: fmt.Sprintf("%s · %s", name.label, group),
		UsedPercent: agent.ClampPercent((1 - f) * 100), WindowDurationMins: &mins,
	}
	switch {
	case b.ResetTime != nil:
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(*b.ResetTime))
		if err != nil {
			return agent.UsageWindow{}, "", false
		}
		// A window resets within its own length after the read. A reset
		// in the past would read a full window as available; one beyond
		// the window's length is not this window's.
		if resetInstant(t, at, time.Duration(mins)*time.Minute) == "" {
			return agent.UsageWindow{}, "", false
		}
		w.ResetsAt = agent.ISOTime(t)
	case b.ResetInSeconds != nil:
		s := *b.ResetInSeconds
		if math.IsNaN(s) || math.IsInf(s, 0) || s <= 0 || s > float64(mins*60) {
			return agent.UsageWindow{}, "", false
		}
		w.ResetsAt = agent.ISOTime(at.Add(time.Duration(s * float64(time.Second))))
	}
	return w, group, true
}
