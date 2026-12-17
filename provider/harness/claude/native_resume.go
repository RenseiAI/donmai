package claude

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// ConversationState locates a session's conversation: the CLI files its
// transcript under the config directory the session reads
// (CLAUDE_CONFIG_DIR, else ~/.claude), in projects/<project>/<id>.jsonl.
// That directory is the operator's own login home, so no file in it is
// declared a session credential: the host never deletes from it. It
// implements agent.ConversationLocator.
func (p *Provider) ConversationState(spec agent.Spec, conversationID string) (agent.ConversationState, bool) {
	dir := interactiveUsageConfigDir(spec.Env)
	if dir == "" || conversationID == "" {
		return agent.ConversationState{}, false
	}
	return agent.ConversationState{Kind: conversation.StateKindClaudeConfig, Path: filepath.Clean(dir)}, true
}

// stageNativeResume copies the predecessor's staged transcript into the
// project directory of this session's cwd, where `claude --resume <id>`
// looks for it. A byte copy of the CLI's own file, never a rewrite; the
// staged copy stays in place.
func stageNativeResume(spec agent.Spec, conversationID string) error {
	resume := spec.NativeResume
	if resume.Harness != "" && resume.Harness != string(agent.HarnessClaudeCode) {
		return fmt.Errorf("native resume of a %s conversation on claude", resume.Harness)
	}
	if resume.ConversationID != conversationID {
		return errors.New("native resume names a different conversation than the resume call")
	}
	dir := interactiveUsageConfigDir(spec.Env)
	if dir == "" || !filepath.IsAbs(spec.Cwd) || !filepath.IsAbs(resume.StagedPath) {
		return errors.New("native resume needs an absolute config dir, cwd and staged path")
	}
	if err := conversation.StageClaudeConfig(resume.StagedPath, dir, spec.Cwd, conversationID); err != nil {
		return fmt.Errorf("stage retained transcript: %w", err)
	}
	return nil
}

// NativeResumeFixtureLaunch runs the launch preparation a native resume
// makes, without starting the CLI: it stages spec.NativeResume's transcript
// into the config directory spec.Env names and returns the conversation-id
// arguments the CLI would receive — the headless argv for an autonomous
// spec, the interactive id pair for an interactive one. The capability
// matrix's resume fixture calls it to compute resume qualification.
func NativeResumeFixtureLaunch(spec agent.Spec) ([]string, error) {
	if spec.NativeResume == nil {
		return nil, errors.New("native resume fixture needs spec.NativeResume")
	}
	if err := stageNativeResume(spec, spec.NativeResume.ConversationID); err != nil {
		return nil, err
	}
	if spec.Interactive != nil {
		flag, id := interactiveIDArgs(spec)
		return []string{flag, id}, nil
	}
	argv, _ := buildArgs(spec, "", spec.NativeResume.ConversationID, "")
	return argv, nil
}
