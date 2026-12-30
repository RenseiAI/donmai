//go:build !darwin && !linux

package claude

import "errors"

// tryTrustFileLock has no kernel lock here; the lock directory alone
// serializes the writers.
func tryTrustFileLock(string) (unlock func(), err error) {
	return nil, errors.ErrUnsupported
}
