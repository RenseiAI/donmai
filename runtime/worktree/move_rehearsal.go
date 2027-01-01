package worktree

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// Capture disk names, modes and empty directories before deciding whether
// to rehearse. Git trees alone can hide a case or executable-bit change.
type moveSourceScan struct {
	files   map[string]moveFile
	ignored map[string]bool
}

func scanMoveSource(ctx context.Context, dir string, rec *MoveCheckpointRepo) (moveSourceScan, error) {
	ignored := make(map[string]bool, len(rec.IgnoredFiles))
	for _, p := range rec.IgnoredFiles {
		ignored[p] = true
	}
	digest := sha256.New()
	files, empty, err := scanMoveFolder(ctx, dir, ignored, digest)
	if err != nil {
		return moveSourceScan{}, err
	}
	rec.IgnoredFiles = append(rec.IgnoredFiles, empty...)
	slices.Sort(rec.IgnoredFiles)
	rec.diskTree = string(digest.Sum(nil))
	return moveSourceScan{files: files, ignored: ignored}, nil
}

// Borrow only local objects. This repository has no remote or promisor.
func rehearseMove(ctx context.Context, repo discoveredWorkareaRepo, target, objects string, rec *MoveCheckpointRepo, source moveSourceScan) error {
	dst := moveRepository{target, moveCheckpointHardenedConfig()}
	if _, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(dst.config, "init", "--", target)...); err != nil {
		return fmt.Errorf("initialize rehearsal: %w", err)
	}
	if strings.ContainsAny(objects, "\r\n") {
		return errors.New("unsupported object directory name")
	}
	if err := os.WriteFile(filepath.Join(target, ".git", "objects", "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return err
	}
	if len(repo.sparse) > 0 {
		// Only exclude exact absent files. Never interpret a name as a glob.
		var patterns strings.Builder
		patterns.WriteString("/*\n")
		escape := strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[", " ", "\\ ")
		for _, path := range repo.sparse {
			if strings.ContainsAny(path, "\r\n") {
				return fmt.Errorf("cannot rehearse sparse path %q", path)
			}
			fmt.Fprintf(&patterns, "!/%s\n", escape.Replace(path))
		}
		if err := os.WriteFile(filepath.Join(target, ".git", "info", "sparse-checkout"), []byte(patterns.String()), 0o600); err != nil {
			return err
		}
		if _, err := dst.git(ctx, "config", "core.sparseCheckout", "true"); err != nil {
			return err
		}
	}
	if _, err := dst.git(ctx, "update-ref", rec.CheckpointRef, rec.CheckpointSHA); err != nil {
		return err
	}
	checkout, err := resolveMoveCheckout(ctx, MaterializeMoveCheckpointSpec{ExpectedCheckpointSHA: rec.CheckpointSHA, ExpectedBaseCommitSHA: rec.BaseCommitSHA}, target, target, rec.CheckpointRef)
	if err != nil {
		return err
	}
	if _, err := checkout(); err != nil {
		return err
	}
	src := moveRepository{repo.absPath, repo.config}
	return compareMoveFolders(ctx, src, dst, source)
}

type moveFile struct {
	kind       fs.FileMode
	executable bool
	link       string
	digest     string
}

type moveReader struct {
	context.Context
	file *os.File
}

func (r moveReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(p)
}

// Paths are the actual directory entries, even on a case-insensitive volume.
// A nonempty directory's spelling is included in every descendant's name.
func scanMoveFolder(ctx context.Context, dir string, ignored map[string]bool, digest io.Writer) (map[string]moveFile, []string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	files := map[string]moveFile{}
	empty := map[string]bool{}
	buf := make([]byte, 128<<10)
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		delete(empty, filepath.Dir(path))
		if path == ".git" || ignored[path] {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Name() == ".git" {
			return fmt.Errorf("nested checkout %q, move it separately", filepath.Dir(path))
		}
		if d.IsDir() {
			empty[path] = true
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		f := moveFile{kind: info.Mode().Type()}
		switch f.kind {
		case os.ModeSymlink:
			f.link, err = root.Readlink(path)
			if err != nil {
				return err
			}
		case 0:
			f.executable = info.Mode()&0o111 != 0
			file, err := root.Open(path)
			if err != nil {
				return err
			}
			hash := sha256.New()
			_, err = io.CopyBuffer(hash, moveReader{ctx, file}, buf)
			if err = errors.Join(err, file.Close()); err != nil {
				return err
			}
			f.digest = string(hash.Sum(nil))
		default:
			return fmt.Errorf("unsupported file type %s at %q", f.kind, path)
		}
		if digest != nil {
			// WalkDir visits entries in lexical order. Quote arbitrary names
			// and symlink targets so each entry has an unambiguous boundary.
			if _, err := fmt.Fprintf(digest, "%q %d %t %q %x\n", path, f.kind, f.executable, f.link, f.digest); err != nil {
				return err
			}
		}
		files[path] = f
		return nil
	})
	var dirs []string
	for path := range empty {
		dirs = append(dirs, path)
	}
	return files, dirs, err
}

func compareMoveFolders(ctx context.Context, src, dst moveRepository, source moveSourceScan) error {
	a, ignored := source.files, source.ignored
	b, _, err := scanMoveFolder(ctx, dst.dir, ignored, nil)
	if err != nil {
		return err
	}
	for path, f := range a {
		if err := ctx.Err(); err != nil {
			return err
		}
		g, ok := b[path]
		if !ok {
			for other := range b {
				if strings.EqualFold(norm.NFC.String(path), norm.NFC.String(other)) {
					return fmt.Errorf("the file on disk is called %q, Git still records %q; run git mv or git add, then move again", path, other)
				}
			}
			return fmt.Errorf("rebuild missing %q", path)
		}
		switch {
		case f.kind != g.kind:
			return fmt.Errorf("file type differs for %q", path)
		case f.link != g.link:
			return fmt.Errorf("link target differs for %q", path)
		case f.executable != g.executable:
			return fmt.Errorf("executable bit differs for %q", path)
		case f.digest != g.digest:
			return fmt.Errorf("content differs for %q", path)
		}
		delete(b, path)
	}
	for path := range b {
		return fmt.Errorf("unexpected file %q in rebuild", path)
	}
	for _, args := range [][]string{{"symbolic-ref", "HEAD"}, {"rev-parse", "HEAD"}, {"ls-files", "--stage", "-z"}, {"status", "--porcelain", "-z", "-uall", "--ignore-submodules=none"}} {
		left, err := src.git(ctx, args...)
		if err != nil {
			return err
		}
		right, err := dst.git(ctx, args...)
		if err != nil {
			return err
		}
		if args[0] == "status" {
			left = moveStatus(left, ignored)
			right = moveStatus(right, ignored)
		}
		if left != right {
			return fmt.Errorf("git %s differs in rebuild", strings.Join(args, " "))
		}
	}
	return ctx.Err()
}

// A user-level exclusion can be invisible to the isolated status command.
func moveStatus(status string, ignored map[string]bool) string {
	records := strings.Split(status, "\x00")
	return strings.Join(slices.DeleteFunc(records, func(record string) bool {
		path, ok := strings.CutPrefix(record, "?? ")
		if !ok {
			return false
		}
		for filepath.IsLocal(path) && path != "." {
			if ignored[path] {
				return true
			}
			path = filepath.Dir(path)
		}
		return false
	}), "\x00")
}
