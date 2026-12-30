package agent

// wireNoticeKeys is the closed list of notices whose code and data an
// activity carries, and, for each code, the only raw keys it may carry. It
// is the one place that admits a notice's structured detail to the
// activity wire: a notice whose code is not listed sends neither its code
// nor its data, and a raw key not listed for its code is dropped, so a
// notice's raw provider detail never reaches the wire. A notice's text is
// never data. Adding a code or a key here changes the wire contract.
var wireNoticeKeys = map[string][]string{
	MessageDeliveryNoticeCode: {"outcome", "reason", "deliveryId", "denial", "channel"},
	UserTurnNoticeCode:        {"kind", "deliveryId", "textSha256", "outcome", "mayRepeat", "messageTurn"},
}

// WireNoticeKeys returns a copy of the closed list: each notice code an
// activity may carry, with the raw keys it may carry for that code.
func WireNoticeKeys() map[string][]string {
	out := make(map[string][]string, len(wireNoticeKeys))
	for code, keys := range wireNoticeKeys {
		out[code] = append([]string(nil), keys...)
	}
	return out
}

// WireNotice returns the code and data an activity carries for n: its
// code and its non-empty string raw values under the keys the closed list
// allows for that code. A notice whose code is not on the list returns ""
// and nil; data is nil when no allowed key has a value.
func WireNotice(n NoticeEvent) (code string, data map[string]string) {
	keys, ok := wireNoticeKeys[n.Code]
	if !ok {
		return "", nil
	}
	for _, k := range keys {
		v := rawString(n.Raw, k)
		if v == "" {
			continue
		}
		if data == nil {
			data = make(map[string]string, len(keys))
		}
		data[k] = v
	}
	return n.Code, data
}

// rawString is raw's string value under key, for a notice built in
// process (map[string]string) or decoded from JSON (map[string]any).
func rawString(raw any, key string) string {
	switch m := raw.(type) {
	case map[string]string:
		return m[key]
	case map[string]any:
		s, _ := m[key].(string)
		return s
	default:
		return ""
	}
}
