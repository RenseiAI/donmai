//go:build darwin || linux

package sessionshim

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestShimIdentityBindsKernelBoot(t *testing.T) {
	first, second := kernelBootUUID(), kernelBootUUID()
	if first != second {
		t.Fatal("kernel boot UUID changed between reads")
	}
	var raw []byte
	var err error
	if runtime.GOOS == "darwin" {
		raw, err = exec.Command("sysctl", "-n", "kern.bootsessionuuid").Output()
	} else {
		raw, err = os.ReadFile("/proc/sys/kernel/random/boot_id")
	}
	if err != nil {
		t.Fatal(err)
	}
	boot := strings.ToLower(strings.TrimSpace(string(raw)))
	if id, err := uuid.Parse(boot); err != nil || id == uuid.Nil {
		t.Fatal("invalid independent kernel boot UUID")
	}

	a, err := newShimID()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newShimID()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(a, "b1-") || len(a) != 68 || a == b || a[:35] == b[:35] {
		t.Fatal("missing unique boot binding")
	}
	for _, id := range []string{a, b} {
		parts := strings.Split(id, "-")
		if len(parts) != 3 || len(parts[2]) != 32 {
			t.Fatal("malformed boot-bound ID")
		}
		nonce := parts[2]
		digest := sha256.Sum256([]byte(nonce + ":" + boot))
		if parts[1] != hex.EncodeToString(digest[:16]) {
			t.Fatal("shim tag does not match the independently read kernel boot")
		}
		other := uuid.MustParse(boot)
		other[15] ^= 1
		if bindShimBoot(nonce, other.String()) == id {
			t.Fatal("different boot retained the same shim ID")
		}
	}
}

func TestBootTagRequiresKernelUUID(t *testing.T) {
	const nonce = "0123456789abcdef0123456789abcdef"
	const boot = "AAAAAAAA-AAAA-4AAA-AAAA-AAAAAAAAAAAA"
	if bindShimBoot(nonce, "") != nonce || bindShimBoot(nonce, "invalid") != nonce || bindShimBoot(nonce, uuid.Nil.String()) != nonce {
		t.Fatal("failed open")
	}
	if bindShimBoot(nonce, boot) != bindShimBoot(nonce, strings.ToLower(boot)+"\n") || bindShimBoot(nonce, boot) == bindShimBoot(nonce, "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb") {
		t.Fatal("unstable boot tag")
	}
}
