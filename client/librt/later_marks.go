package librt

import (
	"context"
	"sync"
)

// laterMarks tracks the read marks markLater has in flight for one user, so
// an inbox sync can first wait for the marks the user made before it began
// (read-your-writes: read a thread, then sync the inbox, and the thread is
// read). It lives on the per-user App, not a Minder: a thread view runs on
// its team's Minder, the inbox on the user Minder.
//
// Not a sync.WaitGroup: a waiter here runs concurrently with new marks, and
// waits only for those started before it, so a steady stream of reads can't
// hold an inbox sync off.
type laterMarks struct {
	mu       sync.Mutex
	inflight map[*laterMark]struct{}
}

type laterMark struct {
	done chan struct{}
}

// start registers a mark as in flight. The returned func marks it finished;
// call it exactly once, when the mark has been sent or queued.
func (l *laterMarks) start() func() {
	lm := &laterMark{done: make(chan struct{})}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight == nil {
		l.inflight = make(map[*laterMark]struct{})
	}
	l.inflight[lm] = struct{}{}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.inflight, lm)
		close(lm.done)
	}
}

// wait returns once every mark started before the call has finished, or
// with ctx's error if ctx ends first.
func (l *laterMarks) wait(ctx context.Context) error {
	l.mu.Lock()
	pending := make([]*laterMark, 0, len(l.inflight))
	for lm := range l.inflight {
		pending = append(pending, lm)
	}
	l.mu.Unlock()
	for _, lm := range pending {
		select {
		case <-lm.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
