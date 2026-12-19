package runner

import (
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// defaultProvisioningHeartbeatInterval is how often a provisioning worker
// refreshes its provisional progress timestamp while a long clone, toolchain
// install, or dependency fetch is in flight.
const defaultProvisioningHeartbeatInterval = 10 * time.Second

// provisioningReporter publishes pre-harness provisioning progress to the
// session-shim registry (when this worker was launched under the shim launch
// contract) and to any optional observer callback.
//
// While active (between the first SetPhase and Complete/Stop), a background
// ticker periodically refreshes the current phase's timestamp so the daemon
// knows the worker is still alive and making progress during slow clones.
type provisioningReporter struct {
	registry *sessionshim.Registry
	launch   sessionshim.Launch
	self     sessionshim.ProcessIdentity
	observer func(phase sessionshim.ProvisioningPhase, at time.Time)
	now      func() time.Time
	logger   *slog.Logger
	interval time.Duration

	mu       sync.Mutex
	phase    sessionshim.ProvisioningPhase
	lastNano int64
	active   bool
	stopped  bool
	stopCh   chan struct{}
	doneCh   chan struct{}
}

func (r *Runner) startProvisioningReporter() *provisioningReporter {
	var reg *sessionshim.Registry
	var launch sessionshim.Launch
	var self sessionshim.ProcessIdentity

	if l, err := sessionshim.LaunchFromEnv(os.Getenv); err == nil {
		if opened, regErr := sessionshim.NewRegistry(l.RegistryDir); regErr == nil {
			reg = opened
			launch = l
			if proc, selfErr := sessionshim.Self(); selfErr == nil {
				self = proc
			} else {
				self = sessionshim.ProcessIdentity{PID: os.Getpid()}
			}
		} else if r.logger != nil {
			r.logger.Warn("provisioning progress: open shim registry failed", "err", regErr)
		}
	}

	if reg == nil && r.onProvisioningProgress == nil {
		return nil
	}

	interval := r.provisioningHeartbeatInterval
	if interval <= 0 {
		interval = defaultProvisioningHeartbeatInterval
	}
	nowFn := r.now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &provisioningReporter{
		registry: reg,
		launch:   launch,
		self:     self,
		observer: r.onProvisioningProgress,
		now:      nowFn,
		logger:   r.logger,
		interval: interval,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

// SetPhase transitions to phase, publishes progress immediately, and ensures
// the background heartbeat goroutine is running.
func (p *provisioningReporter) SetPhase(phase sessionshim.ProvisioningPhase) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.phase = phase
	p.publishLocked(phase)
	if !p.active {
		p.active = true
		go p.runHeartbeat()
	}
}

// Complete stops the periodic provisioning heartbeat and publishes the
// provisioning-complete ("harness") signal synchronously.
func (p *provisioningReporter) Complete() {
	if p == nil {
		return
	}
	p.stopHeartbeat()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.stopped = true
	p.phase = sessionshim.ProvisioningPhaseHarness
	p.publishLocked(sessionshim.ProvisioningPhaseHarness)
}

// Stop stops the periodic provisioning heartbeat without emitting a
// provisioning-complete signal (used on early error returns).
func (p *provisioningReporter) Stop() {
	if p == nil {
		return
	}
	p.stopHeartbeat()
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
}

func (p *provisioningReporter) stopHeartbeat() {
	p.mu.Lock()
	wasActive := p.active
	if wasActive {
		select {
		case <-p.stopCh:
		default:
			close(p.stopCh)
		}
	}
	p.mu.Unlock()
	if wasActive {
		<-p.doneCh
	}
}

func (p *provisioningReporter) runHeartbeat() {
	defer close(p.doneCh)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.mu.Lock()
			if p.stopped {
				p.mu.Unlock()
				return
			}
			p.publishLocked(p.phase)
			p.mu.Unlock()
		}
	}
}

func (p *provisioningReporter) publishLocked(phase sessionshim.ProvisioningPhase) {
	at := p.now().UTC()
	if ns := at.UnixNano(); ns <= p.lastNano {
		at = time.Unix(0, p.lastNano+1).UTC()
	}
	p.lastNano = at.UnixNano()

	if p.registry != nil {
		rec := sessionshim.NewProvisioningProgress(p.launch.Identity, p.launch.ProcessEpoch, p.self, phase, at)
		if err := p.registry.PutProvisioningProgress(rec); err != nil && p.logger != nil {
			p.logger.Warn("provisioning progress: publish failed", "phase", string(phase), "err", err)
		}
	}
	if p.observer != nil {
		p.observer(phase, at)
	}
}
