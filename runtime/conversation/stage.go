package conversation

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Staging puts a successor's copy of a retained conversation where the
// harness itself looks for it. It is a byte-for-byte copy of the harness's
// own files into the successor's state location: no message is rewritten,
// summarized or synthesized.

// ErrNothingStaged reports a staged copy that holds no conversation file
// for the requested id.
var ErrNothingStaged = errors.New("conversation: the staged copy holds no file of this conversation")

// StageCodexHome copies the staged rollout files (sessions/...) into
// codexHome/sessions, where the harness finds a thread by id on resume.
func StageCodexHome(staged, codexHome, conversationID string) error {
	src := filepath.Join(staged, "sessions")
	found := false
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("conversation: walk staged rollouts: %w", err)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		found = found || strings.Contains(d.Name(), conversationID)
		rel, err := filepath.Rel(staged, path)
		if err != nil {
			return fmt.Errorf("conversation: relative path: %w", err)
		}
		return copyFile(path, filepath.Join(codexHome, rel))
	})
	if err != nil {
		return err
	}
	if !found {
		return ErrNothingStaged
	}
	return nil
}

// ClaudeProjectDirName is the project directory name the Claude CLI files a
// working directory's transcripts under: every character outside
// [A-Za-z0-9] becomes '-'.
func ClaudeProjectDirName(cwd string) string {
	var b strings.Builder
	for _, r := range cwd {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// StageClaudeConfig copies the staged transcript (and its sidechain
// directory, when present) into configDir/projects/<project of cwd>/, so
// `claude --resume <id>` run from cwd finds it. The project directory is
// written for both the literal and the symlink-resolved cwd when they
// differ, because the CLI files a session under the path it resolved.
func StageClaudeConfig(staged, configDir, cwd, conversationID string) error {
	if !filepath.IsAbs(configDir) || !filepath.IsAbs(cwd) {
		return errors.New("conversation: claude config dir and cwd must be absolute")
	}
	projects := filepath.Join(staged, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNothingStaged
		}
		return fmt.Errorf("conversation: read staged projects: %w", err)
	}
	var source string
	for _, e := range entries {
		candidate := filepath.Join(projects, e.Name())
		if info, err := os.Lstat(filepath.Join(candidate, conversationID+".jsonl")); e.IsDir() && err == nil && info.Mode().IsRegular() {
			source = candidate
			break
		}
	}
	if source == "" {
		return ErrNothingStaged
	}
	targets := []string{ClaudeProjectDirName(filepath.Clean(cwd))}
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		if name := ClaudeProjectDirName(resolved); name != targets[0] {
			targets = append(targets, name)
		}
	}
	for _, target := range targets {
		dst := filepath.Join(configDir, "projects", target)
		if err := copyFile(filepath.Join(source, conversationID+".jsonl"), filepath.Join(dst, conversationID+".jsonl")); err != nil {
			return err
		}
		side := filepath.Join(source, conversationID)
		if info, err := os.Lstat(side); err == nil && info.IsDir() {
			if err := CopyTree(side, filepath.Join(dst, conversationID)); err != nil {
				return err
			}
		}
	}
	return nil
}
