package acp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ErrOutsideRoots is returned by a RootedReader for a path outside every
// root.
var ErrOutsideRoots = errors.New("acp: path is outside the readable roots")

// RootedReader serves fs/read_text_file from a fixed set of directories.
// Paths must be absolute and inside a root; reads go through os.Root, so a
// symbolic link cannot lead outside the root it was found in.
type RootedReader struct {
	roots []string
	// MaxBytes bounds the bytes read for one request. Zero means
	// DefaultMaxMessageBytes, which is also the most a response can carry.
	MaxBytes int64
}

// NewRootedReader returns a reader bounded to the given absolute
// directories.
func NewRootedReader(roots ...string) (*RootedReader, error) {
	if len(roots) == 0 {
		return nil, errors.New("acp: a rooted reader needs at least one root")
	}
	clean := make([]string, 0, len(roots))
	for _, r := range roots {
		if !filepath.IsAbs(r) {
			return nil, fmt.Errorf("acp: root %q must be an absolute path", r)
		}
		clean = append(clean, filepath.Clean(r))
	}
	return &RootedReader{roots: clean}, nil
}

// ReadTextFile implements ReadTextFileFunc.
func (r *RootedReader) ReadTextFile(_ context.Context, req ReadTextFileRequest) (string, error) {
	if !filepath.IsAbs(req.Path) {
		return "", &RPCError{Code: CodeInvalidParams, Message: "path must be absolute"}
	}
	p := filepath.Clean(req.Path)
	for _, root := range r.roots {
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return r.read(root, rel, req)
	}
	return "", &RPCError{Code: CodeInvalidParams, Message: ErrOutsideRoots.Error()}
}

func (r *RootedReader) read(root, rel string, req ReadTextFileRequest) (string, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return "", fmt.Errorf("acp: open root: %w", err)
	}
	defer func() { _ = dir.Close() }()
	f, err := dir.Open(rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	limit := r.MaxBytes
	if limit <= 0 {
		limit = DefaultMaxMessageBytes
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > limit {
		return "", &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("file exceeds %d bytes", limit)}
	}
	return sliceLines(string(b), req.Line, req.Limit), nil
}

// sliceLines applies the 1-based start line and line limit.
func sliceLines(s string, line, limit *int) string {
	if line == nil && limit == nil {
		return s
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	start := 0
	if line != nil && *line > 1 {
		start = *line - 1
	}
	if start >= len(lines) {
		return ""
	}
	lines = lines[start:]
	if limit != nil && *limit >= 0 && *limit < len(lines) {
		lines = lines[:*limit]
	}
	return strings.Join(lines, "")
}
