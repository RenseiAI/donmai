package antigravity

import "sync"

// maxRememberedNoReopen bounds how many program session ids the provider
// remembers as not reopenable. Once full, the oldest id is forgotten first.
// A forgotten id costs only what an unknown one costs: the next Resume of
// it starts the program and asks again. One session normally has one
// provider of its own, so the bound matters only to an embedder that keeps
// one provider for many sessions.
const maxRememberedNoReopen = 256

// noReopenMemory remembers, for the life of the Provider, the program
// sessions whose program answered initialize advertising neither
// session/resume nor session/load. Resume refuses such a session without
// starting the program again only to read the same answer. It holds session
// ids and nothing else: no answer about sign-in, nothing on disk, nothing
// shared with another Provider. A program that does advertise reopening is
// never remembered, so its sessions are resumed exactly as before.
type noReopenMemory struct {
	mu    sync.Mutex
	ids   map[string]struct{}
	order []string
}

// remember records that the program serving sessionID cannot reopen it.
func (m *noReopenMemory) remember(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.ids[sessionID]; ok {
		return
	}
	if m.ids == nil {
		m.ids = map[string]struct{}{}
	}
	if len(m.order) >= maxRememberedNoReopen {
		delete(m.ids, m.order[0])
		m.order = m.order[1:]
	}
	m.ids[sessionID] = struct{}{}
	m.order = append(m.order, sessionID)
}

// known reports whether sessionID was remembered as not reopenable.
func (m *noReopenMemory) known(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.ids[sessionID]
	return ok
}
