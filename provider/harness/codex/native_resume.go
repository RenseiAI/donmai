package codex

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// ConversationState locates a headless session's thread: the rollout files
// live under the Provider's private CODEX_HOME, and the auth link and the
// MCP gateway fallback bearer there are credentials the host deletes when
// the session ends. It implements agent.ConversationLocator.
func (p *Provider) ConversationState(spec agent.Spec, conversationID string) (agent.ConversationState, bool) {
	// An interactive session runs in its own home (often the operator's
	// ambient one), never this Provider's headless home; its locator is the
	// shim registry's resume key instead.
	if spec.Interactive != nil || p.privateHome() == "" || conversationID == "" {
		return agent.ConversationState{}, false
	}
	home := filepath.Clean(p.privateHome())
	return agent.ConversationState{
		Kind: conversation.StateKindCodexHome,
		Path: home,
		CredentialFiles: []string{
			filepath.Join(home, codexAuthFileName),
			filepath.Join(home, codexMCPGatewayFallbackFile),
		},
	}, true
}

// stageNativeResume copies the predecessor's staged rollout into this
// Provider's private CODEX_HOME, where thread/resume finds the thread by id.
// It is a byte copy of Codex's own files; the staged copy is left in place.
func stageNativeResume(home string, resume *agent.NativeResume, threadID string) error {
	if resume == nil {
		return nil
	}
	if resume.Harness != "" && resume.Harness != string(agent.HarnessCodex) {
		return fmt.Errorf("native resume of a %s conversation on codex", resume.Harness)
	}
	if resume.ConversationID != threadID {
		return errors.New("native resume names a different thread than the resume call")
	}
	if !filepath.IsAbs(resume.StagedPath) || home == "" {
		return errors.New("native resume needs an absolute staged path and a private home")
	}
	if err := conversation.StageCodexHome(resume.StagedPath, home, threadID); err != nil {
		return fmt.Errorf("stage retained rollout: %w", err)
	}
	return nil
}

// privateHome is the Provider's private CODEX_HOME, or "" when it has none.
func (p *Provider) privateHome() string {
	if p == nil || p.config == nil {
		return ""
	}
	return p.config.home
}

// NativeResumeFixtureLaunch runs the launch preparation a native resume
// makes, without starting the app-server: it stages resume's rollout into
// home (a private CODEX_HOME) and returns the thread/resume params the
// adapter would send. The capability matrix's resume fixture calls it to
// compute resume qualification.
func NativeResumeFixtureLaunch(home string, resume *agent.NativeResume) (map[string]any, error) {
	if resume == nil {
		return nil, errors.New("native resume fixture needs a native resume block")
	}
	if err := stageNativeResume(home, resume, resume.ConversationID); err != nil {
		return nil, err
	}
	return threadResumeParams(resume.ConversationID, denyPlan{}), nil
}

// ResolveConversation reports the interactive session's codex thread and
// where it lives: the thread the app-server reported for a named session,
// otherwise the newest top-level rollout under the session's CODEX_HOME
// that names this session's cwd and started after the session did. Only a
// private per-session home declares credential files (its auth link and
// gateway bearer); the operator's ambient home declares none, so the host
// never deletes the operator's own login. It implements
// agent.ConversationResolver.
func (h *interactiveConversationHandle) ResolveConversation() (string, agent.ConversationState, bool) {
	home := h.home
	if home == "" {
		ambient, err := ambientCodexHome()
		if err != nil {
			return "", agent.ConversationState{}, false
		}
		home = ambient
	}
	home = filepath.Clean(home)
	var id string
	if h.resolveThread != nil {
		id = h.resolveThread()
	}
	if id == "" {
		id, _ = conversation.ResolveCodexThread(home, h.cwd, h.startedAt)
	}
	if id == "" || findThreadRollout(home, id) == "" {
		return "", agent.ConversationState{}, false
	}
	state := agent.ConversationState{Kind: conversation.StateKindCodexHome, Path: home}
	if strings.HasPrefix(filepath.Base(home), codexHomePrefix) {
		state.CredentialFiles = []string{
			filepath.Join(home, codexAuthFileName),
			filepath.Join(home, codexMCPGatewayFallbackFile),
		}
	}
	return id, state, true
}

// interactiveNativeResumeSpec turns an interactive successor's spec into
// the attach-to-existing shape the TUI already supports: the thread id as
// the session name with ResumeExisting set, so the launch runs
// `codex resume <thread-id>` (over the named app-server, which resumes the
// thread by id before the PTY starts).
func interactiveNativeResumeSpec(spec agent.Spec, threadID string) (agent.Spec, error) {
	if threadID == "" || spec.NativeResume == nil || spec.Interactive == nil {
		return spec, errors.New("an interactive native resume needs a thread id and a native resume block")
	}
	if spec.NativeResume.ConversationID != threadID {
		return spec, errors.New("native resume names a different thread than the resume call")
	}
	interactive := *spec.Interactive
	interactive.ResumeExisting = true
	spec.Interactive = &interactive
	spec.SessionName = threadID
	return spec, nil
}

// stageInteractiveNativeResume copies a native successor's staged rollout
// into the CODEX_HOME its TUI runs under, before the launch looks the
// thread up. A spec without a native resume block stages nothing.
func stageInteractiveNativeResume(home string, spec agent.Spec) error {
	if spec.NativeResume == nil {
		return nil
	}
	return stageNativeResume(home, spec.NativeResume, spec.SessionName)
}

// NativeResumeInteractiveFixtureLaunch runs the launch preparation an
// interactive native resume makes, without starting the TUI: it stages
// spec.NativeResume's rollout into home and returns the argv the TUI would
// receive. The capability matrix's resume fixture calls it to compute
// resume qualification for the interactive adapter versions.
func NativeResumeInteractiveFixtureLaunch(home string, spec agent.Spec) ([]string, error) {
	if spec.NativeResume == nil {
		return nil, errors.New("native resume fixture needs spec.NativeResume")
	}
	resumed, err := interactiveNativeResumeSpec(spec, spec.NativeResume.ConversationID)
	if err != nil {
		return nil, err
	}
	if err := stageInteractiveNativeResume(home, resumed); err != nil {
		return nil, err
	}
	launch, err := buildInteractiveLaunch(resumed)
	if err != nil {
		return nil, err
	}
	return launch.argv, nil
}

// NativeResumeInteractiveFixtureCapture runs the capture an interactive
// session's handle makes (ResolveConversation) for a TUI that wrote its
// rollouts under home, ran in cwd and started at startedAt, without a PTY.
// The capability matrix's resume fixture calls it.
func NativeResumeInteractiveFixtureCapture(home, cwd string, startedAt time.Time) (string, agent.ConversationState, bool) {
	h := &interactiveConversationHandle{cwd: cwd, home: home, startedAt: startedAt}
	return h.ResolveConversation()
}
