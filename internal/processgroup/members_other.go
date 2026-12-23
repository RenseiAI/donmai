//go:build unix && !darwin && !linux

package processgroup

import "errors"

// readMembers has no kernel listing here, so no group is ever proven ended.
func readMembers(int) ([]member, error) {
	return nil, errors.New("not supported on this platform")
}
