package agent

import "testing"

// TestHarnessAuthorityBindsSpeed pins speed into the prepared-harness
// authority digest: a plan compiled for fast cannot be applied to a spec that
// asks for standard (or a different provider mapping), while a spec without a
// speed keeps the pre-field projection (no speed digest keys).
func TestHarnessAuthorityBindsSpeed(t *testing.T) {
	t.Parallel()
	base := Spec{Prompt: "p", Model: "m"}
	fast := base
	fast.Speed = SpeedFast
	fastParam := fast
	fastParam.SpeedParam = map[string]any{"service_tier": "priority"}

	digest := func(s Spec) string { return digestAuthorityProjection(newHarnessAuthorityProjection(s, nil)) }
	if digest(base) == digest(fast) {
		t.Error("authority digest ignores Speed")
	}
	if digest(fast) == digest(fastParam) {
		t.Error("authority digest ignores SpeedParam")
	}
	fields := authorityFieldDigests(newHarnessAuthorityProjection(base, nil))
	for _, key := range []string{"speed", "speedParam"} {
		if _, ok := fields[key]; ok {
			t.Errorf("field digests carry %q for a spec without a speed", key)
		}
	}
	fields = authorityFieldDigests(newHarnessAuthorityProjection(fastParam, nil))
	for _, key := range []string{"speed", "speedParam"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("field digests miss %q for a spec with a speed", key)
		}
	}
}
