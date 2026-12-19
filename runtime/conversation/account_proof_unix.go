//go:build !windows

package conversation

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// openOwnedDir opens dir with O_DIRECTORY|O_NOFOLLOW and verifies that it is
// owned by this process's uid and grants no group or other permissions.
func openOwnedDir(dir string) (int, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err := verifyOwnedFD(fd, "directory", unix.S_IFDIR); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// verifyOwnedDir checks that dir is a non-symlink directory owned by this
// process's uid with no group or other permissions.
func verifyOwnedDir(dir string) error {
	fd, err := openOwnedDir(dir)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// readOwnedFileInDir opens dir with O_NOFOLLOW|O_DIRECTORY, verifies dir
// ownership and permissions, then opens name relative to dir with O_NOFOLLOW,
// verifies regular-file ownership and permissions, and reads up to maxBytes.
func readOwnedFileInDir(dir, name string, maxBytes int64) ([]byte, error) {
	dirFD, err := openOwnedDir(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFD) }()

	fileFD, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, fs.ErrNotExist
		}
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	f := os.NewFile(uintptr(fileFD), name) //nolint:gosec // G115: fileFD is non-negative after err check.
	defer func() { _ = f.Close() }()

	if err := verifyOwnedFD(fileFD, name, unix.S_IFREG); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", name, maxBytes)
	}
	return data, nil
}

func verifyOwnedFD(fd int, what string, wantType uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", what, err)
	}
	mode := uint32(st.Mode) //nolint:gosec // G115: widening platform mode bits is lossless.
	if mode&unix.S_IFMT != wantType {
		return fmt.Errorf("%s is not the expected file type", what)
	}
	if st.Uid != uint32(os.Getuid()) { //nolint:gosec // G115: uid is non-negative on unix.
		return fmt.Errorf("%s is owned by uid %d, not current uid %d", what, st.Uid, os.Getuid())
	}
	if perm := mode & 0o777; perm&0o077 != 0 {
		return fmt.Errorf("%s mode %04o grants group or other access", what, perm)
	}
	return nil
}

type fileIdentity struct {
	dev  uint64
	ino  uint64
	size int64
}

func openRegularNoFollow(path string) (*os.File, fileIdentity, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fileIdentity{}, err
	}
	f := os.NewFile(uintptr(fd), path) //nolint:gosec // G115: fd is non-negative after err check.
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = f.Close()
		return nil, fileIdentity{}, err
	}
	mode := uint32(st.Mode) //nolint:gosec // G115: widening platform mode bits is lossless.
	if mode&unix.S_IFMT != unix.S_IFREG {
		_ = f.Close()
		return nil, fileIdentity{}, errors.New("not a regular file")
	}
	return f, fileIdentity{
		dev:  uint64(st.Dev), //nolint:gosec // G115: device id is an opaque identity token.
		ino:  st.Ino,
		size: st.Size,
	}, nil
}
