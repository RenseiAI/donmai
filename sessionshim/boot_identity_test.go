//go:build darwin || linux

package sessionshim

import (
	"strings"
	"testing"
)

func TestShimIdentityBindsKernelBoot(t *testing.T) {
	a, err := newShimID()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newShimID()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(a, "b1-") || len(a) != 68 || a == b || a[:35] == b[:35] {
		t.Fatalf("missing unique boot binding: %q %q", a, b)
	}
}

func TestBootTagRequiresKernelUUID(t *testing.T) {
	const nonce = "0123456789abcdef0123456789abcdef"
	const boot = "AAAAAAAA-AAAA-4AAA-AAAA-AAAAAAAAAAAA"
	if bindShimBoot(nonce, "") != nonce || bindShimBoot(nonce, "invalid") != nonce {
		t.Fatal("failed open")
	}
	if bindShimBoot(nonce, boot) != bindShimBoot(nonce, strings.ToLower(boot)+"\n") || bindShimBoot(nonce, boot) == bindShimBoot(nonce, "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb") {
		t.Fatal("unstable boot tag")
	}
}
