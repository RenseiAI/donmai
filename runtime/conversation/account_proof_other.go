//go:build windows

package conversation

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func verifyOwnedDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("not a regular directory")
	}
	return nil
}

func readOwnedFileInDir(dir, name string, maxBytes int64) ([]byte, error) {
	if err := verifyOwnedDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := os.Open(path) //nolint:gosec // G304: verified non-symlink regular file under private home.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", name, maxBytes)
	}
	return data, nil
}

type fileIdentity struct {
	dev  uint64
	ino  uint64
	size int64
}

func openRegularNoFollow(path string) (*os.File, fileIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fileIdentity{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fileIdentity{}, errors.New("not a regular file")
	}
	f, err := os.Open(path) //nolint:gosec // G304: verified non-symlink regular file.
	if err != nil {
		return nil, fileIdentity{}, err
	}
	return f, fileIdentity{size: info.Size()}, nil
}
