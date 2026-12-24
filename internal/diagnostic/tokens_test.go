package diagnostic

import (
	"strings"
	"testing"
)

// The tokens in this file are made up and put together here, so that no
// secret scanner takes the file for a leak.
const (
	fake20 = "Fake0Fake1Fake2Fake3"
	fake36 = fake20 + "Fake4Fake5Fake6F"
	// {"alg":"none"} and {"sub":"made-up"}.
	fakeJWTHead = "eyJ" + "hbGciOiJub25lIn0"
	fakeJWTBody = "eyJ" + "zdWIiOiJtYWRlLXVwIn0"
	fakeJWT     = fakeJWTHead + "." + fakeJWTBody + ".made-up_signature-0123"
)

func TestTokensAreMaskedAndRefused(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		token string
		// maskOnly tokens are masked in output but do not stop a backup.
		maskOnly bool
	}{
		{name: "GitHub fine-grained", token: "github" + "_pat_" + fake20 + "_" + fake36},
		{name: "GitHub classic", token: "gh" + "p_" + fake36},
		{name: "GitHub OAuth", token: "gh" + "o_" + fake36},
		{name: "GitHub user", token: "gh" + "u_" + fake36},
		{name: "GitHub installation", token: "gh" + "s_" + fake36},
		{name: "GitHub refresh", token: "gh" + "r_" + fake36},
		{name: "GitHub installation with a web token", token: "gh" + "s_123456_" + fakeJWT},
		{name: "GitHub, cut short", token: "gh" + "p_Fake0Fake1", maskOnly: true},
		{name: "AWS access key id", token: "AK" + "IA" + "FAKEFAKEFAKE2345"},
		{name: "AWS temporary access key id", token: "AS" + "IA" + "FAKEFAKEFAKE2345"},
		{name: "JSON web token", token: fakeJWT},
		{name: "JSON web token without signature", token: fakeJWTHead + "." + fakeJWTBody},
		{name: "encrypted JSON web token", token: fakeJWTHead + "..made-up-iv0.made_up_text.made-up-tag"},
		{name: "Slack", token: "xo" + "xb-1234567890-" + fake20},
		{name: "Anthropic", token: "sk" + "-ant-api03-Fake_Fake-" + fake36},
		{name: "Anthropic, cut short", token: "sk" + "-ant-Fake0Fake1"},
		{name: "OpenAI project", token: "sk" + "-proj-Fake_Fake-" + fake36},
		{name: "OpenAI", token: "sk" + "-" + fake36},
		{name: "payment", token: "sk" + "_live_" + fake20, maskOnly: true},
		{name: "Linear", token: "lin" + "_api_" + fake36},
		{name: "machine", token: "dmk" + "_0123456789abcdef0123"},
		{name: "registration", token: "rsk" + "_live_" + fake20, maskOnly: true},
	}
	around := []struct{ name, before, after string }{
		{"alone", "", ""},
		{"in a sentence", "the server refused ", ", try again"},
		{"at the end of a sentence", "refused: ", "."},
		{"quoted", `value "`, `" is wrong`},
		{"in brackets", "(", ")"},
		{"after an escaped line break", `first line\n`, `\nlast line`},
		{"in a query", "https://example.test/x?a=1&b=", "&c=2"},
		{"between lines", "first\n", "\nlast"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, a := range around {
				in := a.before + tc.token + a.after
				// The escape before a token may go with it.
				want := a.before + redactedMarker + a.after
				got := Redact(in)
				if got != want && got != strings.Replace(want, `\n`+redactedMarker, redactedMarker, 1) {
					t.Errorf("%s: Redact(%q) = %q; want %q", a.name, in, got, want)
				}
				if Unredacted(got) {
					t.Errorf("%s: Redact(%q) = %q, which still reads as unredacted", a.name, in, got)
				}
				if !HasToken(in) {
					t.Errorf("%s: HasToken(%q) = false", a.name, in)
				}
				if spans := TokenSpans([]byte(in)); len(spans) != 1 || !strings.HasSuffix(in[spans[0][0]:spans[0][1]], tc.token) {
					t.Errorf("%s: TokenSpans(%q) = %v; want the token once and whole", a.name, in, spans)
				}
				if got := RefuseToken(in); got == tc.maskOnly {
					t.Errorf("%s: RefuseToken(%q) = %v; want %v", a.name, in, got, !tc.maskOnly)
				}
			}
			if !tc.maskOnly && !RefuseToken("word"+tc.token) {
				t.Errorf("RefuseToken misses %q inside a word", tc.token)
			}
		})
	}
}

func TestOrdinaryTextStaysReadable(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"commit 13e2c49359a6af4a6824648b2a06df829d5375ac",
		"13E2C49359A6AF4A6824648B2A06DF829D5375AC",
		"HEAD is now at e490972d runner: name a slow policy extension",
		"sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"index 0a1b2c3..4d5e6f7 100644",
		"the session 0198c7c8-5b1e-7d20-9c55-1f2e3d4c5b6a ended",
		"sess_0198c7c85b1e7d209c551f2e3d4c5b6a",
		"wrk_4af3cdab9a81 took sess_01a274f401df71c1",
		"refs/wip/0198c7c8-5b1e-7d20-9c55-1f2e3d4c5b6a/2",
		"feature/task-list-with-a-rather-long-name-0123456789",
		"risk-assessment-for-the-disk-and-desk-handling",
		"open /var/folders/zz/T/donmai-worktree-1234567890/runner.go",
		"example.test/module@v0.0.0-20261224055900-13e2c49359a6",
		"error: failed to push some refs to 'https://example.test/owner/repo.git'",
		"high_availability_configuration_for_all_regions",
		"undefined: ghc_version_of_the_toolchain",
		"--- FAIL: TestRestartPreflight_SessionPopulationAndPriorStateMatrix (0.01s)",
		"--- FAIL: TestInFlight_ReservationSurvivesTheRestart (0.01s)",
		"ASIA_PACIFIC_SOUTHEAST_REGION and AKIA are only words",
		"2026-12-24T11:08:30.489Z took 391.7s",
		"the file eyJ.txt was not found",
	} {
		if got := Redact(text); got != text {
			t.Errorf("Redact(%q) = %q; want it unchanged", text, got)
		}
		if HasToken(text) || len(TokenSpans([]byte(text))) > 0 {
			t.Errorf("a token was found in %q", text)
		}
	}
}

// TestRefuseTokenAllowsTestNames: a test file with such a name in it does not
// stop a backup.
func TestRefuseTokenAllowsTestNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"TestRestartPreflight_SessionPopulationAndPriorStateMatrix", "TestInFlight_ReservationSurvivesTheRestart"} {
		if RefuseToken(name) {
			t.Errorf("a token was found in %q", name)
		}
	}
}

func TestRedactSecretKeyAssignments(t *testing.T) {
	t.Parallel()
	value := "made/up+value/" + fake20
	for _, name := range []string{"AWS_SECRET_ACCESS_KEY", "aws_secret_access_key", "SECRET_KEY", "secretKey", "SecretAccessKey"} {
		for _, sep := range []string{"=", ": ", `": "`} {
			if got := Redact(name + sep + value); strings.Contains(got, fake20) || !strings.HasPrefix(got, name) {
				t.Errorf("Redact(%q) = %q; want the name without the value", name+sep+value, got)
			}
		}
	}
}

func TestHasTokenPrefix(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]bool{
		"gh" + "p_x": true, "gh" + "s_x": true, "github" + "_pat_x": true, "sk" + "-x": true, "SK" + "-x": true,
		"lin" + "_api_x": true, "dmk" + "_x": true, "rsk" + "_x": true, "rsp" + "_x": true, "xo" + "xb-x": true,
		"my-login": false, "sess_1": false, "ghe_prod": false, "github-login": false, "x ghp_x": false, "": false,
	} {
		if got := HasTokenPrefix(s); got != want {
			t.Errorf("HasTokenPrefix(%q) = %v; want %v", s, got, want)
		}
	}
}
