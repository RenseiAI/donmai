package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/runtime/state"
)

// resumeBriefingFile is where a briefing too large for the harness's
// launch arguments is written, inside the session's checkout-resident
// runner state directory (never committed, never untracked noise).
const resumeBriefingFile = "resume-briefing.md"

// launchPrompts are the user messages a session can start with. Everything
// that is known before launch goes into them, so a plan compiled from them
// covers what the harness is sent.
type launchPrompts struct {
	// first is the session's first user turn.
	first string
	// fallback is the first user turn of the fresh conversation that replaces
	// an automatic native resume the harness did not start. Empty when there
	// is no such fallback or it starts with first as well.
	fallback string
}

// launchPromptsFor decides qw's launch prompts; rendered is the user prompt
// the prompt builder composed. The host compiles the prepared plan from them
// and the runner launches with them, so both must come from this function. It
// therefore uses only the work and the provider, never the launch's own
// surroundings such as the working directory, and has no side effects.
func launchPromptsFor(qw QueuedWork, rendered string, provider agent.Provider) launchPrompts {
	own := rendered
	if qw.isInteractive() {
		own = qw.InitialPrompt
		if own == "" {
			own = briefingSeed(qw.ResumeBriefing, interactiveInitialPromptLimitForProvider(provider))
		}
	}
	nr := qw.NativeResume
	if nr == nil {
		return launchPrompts{first: own}
	}
	prompts := launchPrompts{first: own}
	if strings.TrimSpace(nr.Prompt) != "" {
		// The directive's prompt is the resumed conversation's first new
		// user turn, in place of the session's ordinary prompt.
		prompts.first = nr.Prompt
	}
	if nr.Strict {
		return prompts
	}
	// The fresh conversation starts from the directive's briefing, so the
	// fallback carries the predecessor's context forward.
	fallback := own
	if strings.TrimSpace(nr.Briefing) != "" {
		fallback = nr.Briefing
		if qw.isInteractive() {
			fallback = briefingSeed(nr.Briefing, interactiveInitialPromptLimitForProvider(provider))
		}
	}
	if strings.TrimSpace(fallback) != "" && fallback != prompts.first {
		prompts.fallback = fallback
	}
	return prompts
}

// withBriefedStagePrompt makes the briefing of a headless session that runs
// lossy its stage prompt, which the prompt builder renders. A stage prompt
// the work already carries is kept. An interactive session's briefing is its
// first message instead (launchPromptsFor).
func withBriefedStagePrompt(qw QueuedWork) QueuedWork {
	if !qw.isInteractive() && qw.NativeResume == nil && strings.TrimSpace(qw.ResumeBriefing) != "" {
		if strings.TrimSpace(qw.StagePrompt) == "" {
			qw.StagePrompt = qw.ResumeBriefing
		} else if !prompt.EndsWithMessage(qw.StagePrompt, qw.ResumeBriefing) {
			// Another admitted stage replaces the briefing and its question.
			qw.ResumeHasPrompt = false
		}
	}
	return qw
}

// briefingSeed returns the first user turn that delivers briefing to an
// interactive harness whose launch input holds at most limit bytes. A
// briefing that fits is returned as is. For a larger one the seed points to
// the file writeBriefing writes and gives as much of the briefing's opening
// as fits, so its size never fails the launch. The path is relative to the
// session's working directory, which the host does not know when it compiles
// the plan.
func briefingSeed(briefing string, limit int) string {
	if len(briefing) <= limit {
		return briefing
	}
	seed := fmt.Sprintf("Your briefing from the session you continue (%d bytes) is in the file %s in your working directory. "+
		"Read the whole file before you do anything else. If the file is missing, tell the user and go by the opening below.",
		len(briefing), filepath.ToSlash(filepath.Join(state.AgentDirName, resumeBriefingFile)))
	const opening = "\n\nIt begins:\n"
	if room := limit - len(seed) - len(opening); room > 0 {
		seed += opening + truncateUTF8(briefing, room)
	}
	return truncateUTF8(seed, limit)
}

// writeBriefing writes a briefing briefingSeed only points to, whole, to its
// file under cwd. A briefing that fits the launch input writes nothing.
func writeBriefing(cwd, briefing string, limit int) error {
	if len(briefing) <= limit {
		return nil
	}
	dir := filepath.Join(cwd, state.AgentDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("resume briefing directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, resumeBriefingFile), []byte(briefing), 0o600); err != nil {
		return fmt.Errorf("resume briefing: %w", err)
	}
	return nil
}

// deliverBriefing writes the file an interactive session's briefing needs. A
// file that cannot be written does not fail the launch: the message says what
// to do without it.
func (r *Runner) deliverBriefing(sessionID, cwd, briefing string, provider agent.Provider) {
	if err := writeBriefing(cwd, briefing, interactiveInitialPromptLimitForProvider(provider)); err != nil {
		r.logger.Warn("resume briefing not written; the session starts with its opening only", "sessionId", sessionID, "err", err)
	}
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
