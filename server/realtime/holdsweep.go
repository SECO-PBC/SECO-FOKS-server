package realtime

// Push hold expiry (fork-only, see pushhold.go). A hold is live for holdLease
// after it was last set; its holder keeps it alive by setting it again
// (SetPushHold stamps ctime). When the holder goes down, what the hold kept
// back must still go out, and nobody may be writing: so a background loop
// releases it, not the next send. A send after the expiry still writes 'held'
// rows, and the next sweep queues them.

import (
	"time"

	"github.com/foks-proj/go-foks/server/shared"
)

const (
	// holdLease is how long a hold lives after it was last set. SECO's daemon
	// sets it again every 30 seconds (SECO-FOKS
	// apps/daemon/internal/pushrelease/hold.go, renewInterval): keep this many
	// times longer than that.
	holdLease = 5 * time.Minute

	holdSweepInterval = 10 * time.Second
	// holdSweepTimeout bounds one statement, so a dead pooled connection
	// cannot wedge the loop.
	holdSweepTimeout = 10 * time.Second
)

// ReleaseExpiredHolds queues every held push row, on every host, whose team
// and app have no live hold: the hold expired, or it is gone. It reports how
// many rows it queued. The hold itself stays, and is live again once its
// holder sets it. SKIP LOCKED leaves a row the holder is deciding right now to
// the holder, or to a later sweep.
func ReleaseExpiredHolds(m shared.MetaContext) (int, error) {
	db, err := m.Db(shared.DbTypeRealTime)
	if err != nil {
		return 0, err
	}
	defer db.Release()
	tag, err := db.Exec(
		m.Ctx(),
		`UPDATE push_outbox SET status='queued', mtime=NOW()
		 WHERE (short_host_id, id) IN (
		   SELECT p.short_host_id, p.id
		     FROM push_outbox p
		     JOIN channels c
		       ON c.short_host_id = p.short_host_id AND c.channel_id = p.channel_id
		    WHERE p.status = 'held'
		      AND NOT EXISTS (
		        SELECT 1 FROM push_holds h
		         WHERE h.short_host_id = c.short_host_id
		           AND h.team_id = c.parent_team_id
		           AND h.app_id = c.app_id
		           AND h.ctime > NOW() - $1::interval)
		      FOR UPDATE OF p SKIP LOCKED)`,
		holdLease,
	)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// pingRealTimeDb reports whether the realtime database answers.
func pingRealTimeDb(m shared.MetaContext) error {
	db, err := m.Db(shared.DbTypeRealTime)
	if err != nil {
		return err
	}
	defer db.Release()
	return db.Ping(m.Ctx())
}

// holdSweeper decides when a sweep may run: only after a full lease in which
// the database answered every check. While this server or its database is
// down, no holder can renew, so right after an outage every hold looks expired
// although its holder was up all along. A lease of unbroken service gives a
// running holder the time to renew first.
type holdSweeper struct {
	ping  func() error
	sweep func() (int, error)

	upSince time.Time // zero: no successful check since the last failure
}

// tick runs one check or, once a full lease has passed, one sweep.
func (s *holdSweeper) tick(now time.Time) (int, error) {
	if s.upSince.IsZero() || now.Sub(s.upSince) < holdLease {
		if err := s.ping(); err != nil {
			s.upSince = time.Time{}
			return 0, err
		}
		if s.upSince.IsZero() {
			s.upSince = now
		}
		return 0, nil
	}
	n, err := s.sweep()
	if err != nil {
		s.upSince = time.Time{}
	}
	return n, err
}

// runHoldSweep runs the sweeper every holdSweepInterval until m's context
// ends. Running it in more than one process is harmless: a row is queued once.
func runHoldSweep(m shared.MetaContext) {
	s := holdSweeper{
		ping: func() error {
			mt, cancel := m.WithContextTimeout(holdSweepTimeout)
			defer cancel()
			return pingRealTimeDb(mt)
		},
		sweep: func() (int, error) {
			mt, cancel := m.WithContextTimeout(holdSweepTimeout)
			defer cancel()
			return ReleaseExpiredHolds(mt)
		},
	}
	for {
		n, err := s.tick(time.Now())
		if err != nil {
			m.Warnw("runHoldSweep", "err", err)
		} else if n > 0 {
			m.Infow("runHoldSweep", "released", n)
		}
		select {
		case <-time.After(holdSweepInterval):
		case <-m.Ctx().Done():
			return
		}
	}
}
