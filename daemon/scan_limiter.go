package daemon

import (
	"context"
	"slices"
	"sync"
)

// All pollers, including ones created by embedders, use this same instance.
// Resize it in place so startup order does not matter.
var processScans = &scanLimiter{limit: 1}

type scanQueue struct {
	waiters []chan struct{}
}

type scanLimiter struct {
	mu             sync.Mutex
	limit, running int
	queues         []*scanQueue
	last           *scanQueue
}

func (l *scanLimiter) resize(limit int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = max(1, limit)
	l.grant()
}

func (l *scanLimiter) status() (limit, running, waiting int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, q := range l.queues {
		waiting += len(q.waiters)
	}
	return l.limit, l.running, waiting
}

// Enqueue in receipt order before launching the waiting goroutine.
func (l *scanLimiter) enqueue(q *scanQueue) chan struct{} {
	ready := make(chan struct{})
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(q.waiters) == 0 {
		l.queues = append(l.queues, q)
	}
	q.waiters = append(q.waiters, ready)
	l.grant()
	return ready
}

// grant runs under mu. Rotate nonempty queues after each turn. If the
// previous winner was alone when it queued again, let a new peer go first.
func (l *scanLimiter) grant() {
	for l.running < l.limit && len(l.queues) > 0 {
		if len(l.queues) > 1 && l.queues[0] == l.last {
			l.queues = append(l.queues[1:], l.last)
		}
		q := l.queues[0]
		l.queues = l.queues[1:]
		ready := q.waiters[0]
		q.waiters[0] = nil
		q.waiters = q.waiters[1:]
		if len(q.waiters) > 0 {
			l.queues = append(l.queues, q)
		}
		l.last = q
		l.running++
		close(ready)
	}
}

func (l *scanLimiter) acquire(ctx context.Context, q *scanQueue, ready chan struct{}) bool {
	select {
	case <-ready:
		return true
	case <-ctx.Done():
		l.mu.Lock()
		defer l.mu.Unlock()
		i := slices.Index(q.waiters, ready)
		if i < 0 {
			// A concurrent grant won. The caller owns the slot and must release it.
			return true
		}
		q.waiters = slices.Delete(q.waiters, i, i+1)
		if len(q.waiters) == 0 {
			j := slices.Index(l.queues, q)
			l.queues = slices.Delete(l.queues, j, j+1)
		}
		return false
	}
}

func (l *scanLimiter) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running--
	l.grant()
}
