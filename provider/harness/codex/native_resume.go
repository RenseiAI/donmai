package codex

import (
	"errors"
	"fmt"
	"path/filepath"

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
