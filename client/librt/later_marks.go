package librt

import (
	"context"
	"sync"

	proto "github.com/foks-proj/go-foks/proto/lib"
)

// readFloors is how far this user's own thread views have read each channel,
// as known locally before the server confirms it. markLater raises a floor
// before its view returns and sends the mark afterwards; LocalInbox renders
// a row's read pointer as at least its floor. So the inbox shows a thread
// read as soon as it has been viewed, with no wait on the server: read a
// thread, render the inbox, and it is read, whichever of the mark and an
// inbox sync reaches the server first.
//
// A floor is dropped once the synced row has caught up with it (the server's
// pointer is monotonic, so a caught-up row never falls back), or when the
// server rejects the mark outright. A mark that couldn't reach the server is
// queued as a pending mark, which LocalInbox overlays the same way.
//
// It lives on the per-user App, not a Minder: a thread view runs on its
// team's Minder, the inbox on the user Minder. In memory only: across a
// restart a mark has been sent or queued, and either way the inbox has it.
type readFloors struct {
	mu     sync.Mutex
	floors map[proto.RTChannelID]proto.RTMsgSeq
}

// raise records that the user has read chid through seq.
func (f *readFloors) raise(chid proto.RTChannelID, seq proto.RTMsgSeq) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.floors == nil {
		f.floors = make(map[proto.RTChannelID]proto.RTMsgSeq)
	}
	f.floors[chid] = max(f.floors[chid], seq)
}

// retract drops chid's floor if it is still seq, for a mark the server
// rejected. A floor raised since by a later view stays.
func (f *readFloors) retract(chid proto.RTChannelID, seq proto.RTMsgSeq) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.floors[chid] == seq {
		delete(f.floors, chid)
	}
}

// above returns chid's floor if it is ahead of synced, the read pointer of the
// stored inbox row, and 0 otherwise. A floor the row has caught up with is
// dropped.
func (f *readFloors) above(chid proto.RTChannelID, synced proto.RTMsgSeq) proto.RTMsgSeq {
	f.mu.Lock()
	defer f.mu.Unlock()
	floor, ok := f.floors[chid]
	if !ok {
		return 0
	}
	if floor <= synced {
		delete(f.floors, chid)
		return 0
	}
	return floor
}

// laterMarks tracks the read marks markLater has in flight for one user, so
// a caller (a test) that needs the server to have the moved pointer can wait
// for them (Minder.WaitLaterMarks). Not a sync.WaitGroup: a waiter may run
// concurrently with new marks, and waits only for those started before it,
// so a steady stream of reads can't hold it off.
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
	return waitFor(ctx, l.snapshot())
}

// snapshot is the set of marks in flight now.
func (l *laterMarks) snapshot() []*laterMark {
	l.mu.Lock()
	defer l.mu.Unlock()
	ret := make([]*laterMark, 0, len(l.inflight))
	for lm := range l.inflight {
		ret = append(ret, lm)
	}
	return ret
}

// waitFor returns once every mark in marks has finished, or with ctx's
// error if ctx ends first.
func waitFor(ctx context.Context, marks []*laterMark) error {
	for _, lm := range marks {
		select {
		case <-lm.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
