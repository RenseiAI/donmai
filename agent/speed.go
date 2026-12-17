package agent

// SpeedLevel is the normalized service-speed tier a session is configured to
// run at. It is a sibling of EffortLevel: effort trades reasoning depth,
// speed trades serving latency (and usually price). Harnesses map it to
// their provider's native knob — e.g. a request-level service tier — either
// through Spec.SpeedParam (the control plane's explicit provider mapping) or
// through their own default mapping for the neutral value.
//
// The empty value means "not configured". SpeedStandard means the provider's
// usual tier. Neither sends anything: a harness never selects a faster (and
// costlier) tier on the session's behalf.
type SpeedLevel string

// SpeedLevel constants, from slowest to fastest.
const (
	SpeedStandard  SpeedLevel = "standard"
	SpeedFast      SpeedLevel = "fast"
	SpeedUltrafast SpeedLevel = "ultrafast"
)

// SpeedLevels lists every known SpeedLevel from slowest to fastest.
func SpeedLevels() []SpeedLevel {
	return []SpeedLevel{SpeedStandard, SpeedFast, SpeedUltrafast}
}

// Known reports whether s is one of the SpeedLevels constants. The empty
// value (not configured) is not a known level.
func (s SpeedLevel) Known() bool {
	for _, level := range SpeedLevels() {
		if s == level {
			return true
		}
	}
	return false
}

// Requested reports whether s asks the harness to change the provider's
// serving tier: any value other than empty or SpeedStandard. Only a
// requested speed needs a harness that supports service speed; an unknown
// value is still "requested" so that admission refuses it rather than
// quietly running at the standard tier.
func (s SpeedLevel) Requested() bool {
	return s != "" && s != SpeedStandard
}
