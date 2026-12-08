// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package kvStore

import (
	"time"

	"github.com/foks-proj/go-foks/lib/core"
	proto "github.com/foks-proj/go-foks/proto/lib"
	"github.com/foks-proj/go-foks/proto/rem"
	"github.com/foks-proj/go-foks/server/shared"
	"github.com/jackc/pgx/v5"
)

func lockCheckPerms(
	m shared.MetaContext,
	tx pgx.Tx,
	pid proto.PartyID,
	role proto.Role,
	lock rem.KVLock,
) error {
	dir, _, err := loadDir(m, tx, pid, lock.Idp.ParentDirID, proto.KVVersion(0))
	if err != nil {
		return err
	}
	bad, err := role.LessThan(dir.WriteRole)
	if err != nil {
		return err
	}
	if bad {
		return core.KVPermssionError{}
	}
	if dir.DaemonLock {
		return authorizeLockedWrite(m, pid)
	}
	return nil
}

// lockAcquire takes the lock on lock.Idp, or overrides an existing holder whose
// lock is at least `timeout` old.
//
// Lock age is decided entirely in SQL, against the database clock -- the same
// clock that wrote ctime (NOW()). An earlier version read ctime back and
// compared it with time.Since() on the app server, which mixed two clocks: any
// offset between the DB host and the app host (colima VM drift locally; a
// separate DB host in production) shifted every lock's effective timeout by
// that offset. Doing it in one statement also makes "check age, then take
// over" atomic, since ON CONFLICT DO UPDATE locks the conflicting row.
func lockAcquire(
	m shared.MetaContext,
	tx pgx.Tx,
	pid proto.PartyID,
	role proto.Role,
	lock rem.KVLock,
	timeout time.Duration,
) error {
	err := lockCheckPerms(m, tx, pid, role, lock)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(
		m.Ctx(),
		`INSERT INTO locks (short_host_id, short_party_id, dir_id, dirent_id, lock_id, ctime)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (short_host_id, short_party_id, dir_id, dirent_id)
		DO UPDATE SET lock_id = EXCLUDED.lock_id, ctime = EXCLUDED.ctime
		WHERE locks.ctime <= EXCLUDED.ctime - $6::BIGINT * INTERVAL '1 millisecond'`,
		int(m.ShortHostID()),
		pid.Shorten().ExportToDB(),
		lock.Idp.ParentDirID.ExportToDB(),
		lock.Idp.DirentID.ExportToDB(),
		lock.LockID.ExportToDB(),
		timeout.Milliseconds(),
	)
	if err != nil {
		return err
	}
	switch tag.RowsAffected() {
	case 1:
		return nil
	case 0:
		return core.KVLockAlreadyHeldError{}
	default:
		return core.UpdateError("locks upsert")
	}
}

func lockRelease(
	m shared.MetaContext,
	tx pgx.Tx,
	pid proto.PartyID,
	role proto.Role,
	lock rem.KVLock,
) error {
	err := lockCheckPerms(m, tx, pid, role, lock)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(
		m.Ctx(),
		`DELETE FROM locks
		WHERE short_host_id=$1 AND short_party_id=$2 AND dir_id=$3 AND dirent_id=$4 AND lock_id=$5`,
		int(m.ShortHostID()),
		pid.Shorten().ExportToDB(),
		lock.Idp.ParentDirID.ExportToDB(),
		lock.Idp.DirentID.ExportToDB(),
		lock.LockID.ExportToDB(),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		// We conclude the delete didn't work because the lock was timed out by another thread.
		return core.KVLockTimeoutError{}
	}
	return nil
}
