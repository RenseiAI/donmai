package sessionshim

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/google/uuid"
)

// Salt each boot witness with the random shim nonce. A bare boot UUID
// would let independent consumers correlate other sessions on this host.
// Missing kernel evidence preserves the old opaque ID and proves nothing.
func bindShimBoot(nonce, boot string) string {
	id, err := uuid.Parse(strings.TrimSpace(boot))
	if err != nil || id == uuid.Nil {
		return nonce
	}
	digest := sha256.Sum256([]byte(nonce + ":" + id.String()))
	return "b1-" + hex.EncodeToString(digest[:16]) + "-" + nonce
}
