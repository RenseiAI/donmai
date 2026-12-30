package diagnostic

import (
	"regexp"
	"strings"
)

// tokenShape is one format in which an issuer writes its tokens.
type tokenShape struct {
	// mask finds the token in output that is masked. It may match a little
	// more than real tokens, but has to leave ordinary text readable.
	mask string
	// refuse finds it in content that must not be published at all; empty
	// means mask. It has no word boundary, so that no surrounding text hides
	// a token.
	refuse string
	// maskOnly keeps a shape that ordinary source code can match out of
	// refuse: a false match there drops the file from a backup.
	maskOnly bool
}

// wordStart is the start of a word. A letter escape before it, as in
// quoted output ("\nsk-..."), counts as one too.
const wordStart = `(?:\b|\\[nrt])`

// jwtShape is a JSON web token: a header that starts with {" and one to four
// further parts, of which the second can be empty (encrypted tokens).
const jwtShape = `eyJ[A-Za-z0-9_-]{8,}\.{1,2}[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]+)*`

// tokenShapes is the only list of token formats in this module. Everything
// that masks or refuses tokens uses it; add a new format here. The first
// shape that matches wins, so a longer format comes before its beginning.
var tokenShapes = []tokenShape{
	// GitHub: installation tokens that carry a JSON web token, fine-grained
	// tokens, all other kinds.
	// Only the letters that GitHub uses: "ght_" also ends a word in names such as
	// TestPreflight_Something.
	{mask: `(?:\\[nrt])?gh[oprsu]_(?:[A-Za-z0-9]+_)?` + jwtShape},
	{mask: `github_pat_[A-Za-z0-9_]{20,}`},
	{mask: `gh[oprsu]_[A-Za-z0-9]{20,}`},
	// The same, cut short or with another separator.
	{mask: wordStart + `(?:gh[oprsu]|github_pat|xox[a-z])[-_][A-Za-z0-9][A-Za-z0-9_-]{7,}`, maskOnly: true},
	// AWS access key ids, lasting and temporary.
	{mask: `(?:AKIA|ASIA)[0-9A-Z]{16}`},
	{mask: jwtShape},
	// Slack.
	{mask: `xox[a-z]-[A-Za-z0-9-]{10,}`},
	// Model providers and payment keys. "sk-" also ends ordinary words
	// ("task-", "disk-"), hence the start of a word.
	{mask: `sk-ant-[A-Za-z0-9_-]{10,}`},
	{mask: wordStart + `(?:sk|rk|pk)-[A-Za-z0-9_-]{8,}`, refuse: `sk-[A-Za-z0-9_-]{20,}`},
	{mask: wordStart + `(?:sk|rk|pk)_(?:(?:live|test)_)?[A-Za-z0-9][A-Za-z0-9-]{8,}[A-Za-z0-9]\b`, maskOnly: true},
	// Issue trackers.
	{mask: `lin_api_[A-Za-z0-9]{20,}`},
	// Machine and registration tokens.
	{mask: wordStart + `dmk_[A-Za-z0-9]{16,}`, refuse: `dmk_[A-Za-z0-9]{16,}`},
	{mask: wordStart + `(?:rsk|rsp)_[A-Za-z0-9_-]{16,}`, maskOnly: true},
}

var (
	maskedToken  = compileTokenShapes(func(s tokenShape) string { return s.mask })
	refusedToken = compileTokenShapes(func(s tokenShape) string {
		switch {
		case s.maskOnly:
			return ""
		case s.refuse != "":
			return s.refuse
		}
		return s.mask
	})
)

func compileTokenShapes(pick func(tokenShape) string) *regexp.Regexp {
	var patterns []string
	for _, shape := range tokenShapes {
		if p := pick(shape); p != "" {
			patterns = append(patterns, p)
		}
	}
	return regexp.MustCompile(strings.Join(patterns, "|"))
}

// HasToken reports whether Redact would mask a token in s.
func HasToken(s string) bool { return maskedToken.MatchString(s) }

// TokenSpans returns the start and end of every token in b, for callers that
// mask in place.
func TokenSpans(b []byte) [][]int { return maskedToken.FindAllIndex(b, -1) }

// RefuseToken reports whether s carries a token anywhere, also inside a word.
// It is for content that must not leave the machine with a token in it.
func RefuseToken(s string) bool { return refusedToken.MatchString(s) }

// tokenPrefixes are the beginnings of the formats above, for HasTokenPrefix.
var tokenPrefixes = regexp.MustCompile(`(?i)^(?:gh[oprsu]_|github_pat_|xox[a-z]-|sk-|lin_api_|dmk_|rsk_|rsp_)`)

// HasTokenPrefix reports whether s starts as a token does, whatever its
// length. It is for fields that hold a reference and never a token.
func HasTokenPrefix(s string) bool { return tokenPrefixes.MatchString(s) }
