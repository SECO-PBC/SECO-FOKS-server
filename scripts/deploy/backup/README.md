# Backups

Nightly, encrypted, off-host backups of a FOKS server host (staging), and the
restore that goes with them.

```
foks-backup.timer (10:30 UTC)
       │
       ▼
server-backup.sh ─ pg_basebackup (one cluster snapshot) + workdir + push relay
       │           ─ restic: encrypt here, deduplicate, upload
       ▼           ─ forget --keep-daily 7 --keep-weekly 4 --prune, check
Hetzner Object Storage bucket                     ─ Datadog: event + foks.backup.* gauges
```

| File | Role |
|---|---|
| `server-backup.sh` | The nightly backup. Safe to run by hand. |
| `server-restore.sh` | Restores a snapshot, on the old host or a fresh one. Destructive. |
| `foks-backup.service`, `foks-backup.timer` | systemd units that run the backup. |

The deploy workflow copies both scripts to `/opt/foks/backup/` on every deploy,
so they follow `main`. The units and credentials are installed once, by hand.

## What a backup holds, and why

A restore drill against a local copy of the stack worked out what a restore
needs. Leaving any of it out means no working server:

- **One consistent snapshot of the whole Postgres cluster.** The databases
  reference each other: the merkle_raft batch counter, the merkle_tree
  bookkeeping and `users.merkle_work_queue` must agree. Separate `pg_dump`s
  taken a few seconds apart don't. `pg_basebackup` takes one snapshot of
  all of them. It runs as the `postgres` role over the container's local
  socket, which `pg_hba.conf` trusts, so no password is involved.
- **`keys/`**: the host keys. A restore with different keys makes the merkle
  signer silently add a second signing key, which every client refuses.
  `server-restore.sh` checks for exactly one.
- **`conf-guest/`**: holds `enc_keys`, which decrypts every certificate
  stored in the database. Without it there is no TLS, so the server is down.
- **`.env`**: the image tag the data was written by. The restore runs that
  tag's `patch-db`.
- **The compose files**, and **`/opt/foks/push-relay`** (its APNs key).

The basebackup is an uncompressed tar on purpose. restic deduplicates it
against the night before, and a compressed one would not deduplicate. In the
drill, a second nightly backup added 1.1 MiB to the repository.

## One-time setup

1. **Bucket.** In the Hetzner Cloud console, create an Object Storage bucket
   (for example `seco-foks-backups`, private) and an S3 access key for it.
2. **Password.** Generate the restic password and **store it in the team
   password manager before anything else**. The backups are encrypted with
   it, and the server is exactly what a restore replaces, so a password that
   exists only on the server makes every backup unreadable when it is needed:
   ```bash
   install -m 600 /dev/null /opt/foks/restic-password
   openssl rand -base64 32 > /opt/foks/restic-password
   ```
3. **`/opt/foks/backup.env`** (mode 600). Copy it into the password manager
   too:
   ```bash
   RESTIC_REPOSITORY=s3:https://<location>.your-objectstorage.com/<bucket>/staging
   RESTIC_PASSWORD_FILE=/opt/foks/restic-password
   AWS_ACCESS_KEY_ID=<access key>
   AWS_SECRET_ACCESS_KEY=<secret key>
   ```
4. **Install and initialize** (Ubuntu's restic package is enough):
   ```bash
   apt-get install -y restic
   mkdir -p /opt/foks/backup
   # The scripts arrive with the next deploy; to start before that, copy
   # server-backup.sh and server-restore.sh there by hand.
   (set -a; . /opt/foks/backup.env; set +a; restic init)
   ```
5. **Units.** Copy `foks-backup.service` and `foks-backup.timer` to
   `/etc/systemd/system/`, then:
   ```bash
   systemctl daemon-reload
   systemctl start foks-backup.service    # the first backup, now
   journalctl -u foks-backup.service -e   # ends with "backup ok: snapshot <id>"
   systemctl enable --now foks-backup.timer
   ```
6. **Datadog.** Each run sends one point per gauge, tagged `env` and
   `service:foks-server`:

   | Metric | Value |
   |---|---|
   | `foks.backup.success` | 1, or 0 for a failed run |
   | `foks.backup.duration_seconds` | how long the run took |
   | `foks.backup.basebackup_bytes` | size of the cluster snapshot |
   | `foks.backup.added_bytes` | new data restic uploaded after deduplication |
   | `foks.backup.repo_bytes` | the repository's stored size |
   | `foks.backup.snapshots` | snapshots kept |

   It also sends an event, `backup_result:ok` or `backup_result:failed`. The
   failed event carries the reason. The "FOKS backups" dashboard shows all
   of it. The "FOKS staging backup failed or missing" monitor alerts when
   `foks.backup.success` is 0, or when it sends nothing for 26 hours, which
   also catches a timer that stopped running.

The service caps the backup at 450 MB of memory and makes it the process the
kernel kills first. The host has 2 GB, shared with Postgres and every FOKS
server.

## Restore

Restore into a stack only after deciding to lose everything since the
snapshot. To pick a snapshot:

```bash
set -a; . /opt/foks/backup.env; set +a
restic snapshots --tag foks
/opt/foks/backup/server-restore.sh <snapshot id | latest> --yes
```

On a **fresh host**, first install Docker and restic, recreate
`/opt/foks/backup.env` and the password file from the password manager, and
log in to `ghcr.io` (as the deploy workflow does) so the snapshot's image can
be pulled. The script restores the workdir, the push relay's files and the
Postgres volume from the snapshot.

The script:
1. Restores the snapshot to `/opt/foks/restore-<time>/`.
2. Stops the push relay and the stack.
3. Copies the workdir and push relay files back.
4. Unpacks the basebackup into the Postgres volume.
5. Runs `patch-db` on every database with the snapshot's own image. It never
   runs `init-db`, which would mint a new server identity.
6. Marks pushes that were queued or held at snapshot time as failed, so they
   aren't sent late.
7. Starts everything, checks that one merkle signing key exists, and prints
   the steps below.

Deploy a newer tag afterwards as usual.

## After a restore

The server has gone back in time, and clients notice. FOKS clients refuse a
server whose history no longer extends what they have seen. That is how they
catch a server rewriting history.

- **Tell users to restart the app.** A device that saw the server after the
  snapshot opens on "Moss's server has gone back in time", and the user taps
  **Reset and reconnect** (SECO-FOKS `server-trust-reset`). It keeps the
  account. Apps that are already running don't notice until restarted. Anything
  made after the snapshot is gone: messages, communities, invitations,
  accounts, and recovery codes, which then silently stop working.
- **Restart every community daemon.** It is a client too, but it starts from
  a fresh FOKS home each time. Its cursors live in team KV, which the restore
  rolled back with the messages.
- **Delete `/opt/foks/restore-<time>/`** once the server is confirmed good.
  It holds the server's keys, unencrypted.

## Restore drill

Every few months, restore the latest snapshot onto a throwaway server. It
proves the bucket, the password in the password manager and the script all
still work. Never drill on staging: the restore stops the stack and replaces
its database.

1. Create a Hetzner VM near the bucket (a cx23 in nbg1 costs about a cent an
   hour), with Ubuntu 24.04 and an SSH key, and install `docker.io`,
   `docker-compose-v2` and `restic`.
2. Keep it quiet, since it gets staging's keys and certificates. Block new
   inbound connections to containers:
   `iptables -I DOCKER-USER -i eth0 -m conntrack --ctstate NEW -j DROP`.
   The push relay doesn't run there, and the script drops queued pushes.
3. Write `/opt/foks/backup.env` and `/opt/foks/restic-password` **from the
   password manager**, not from staging. That checks the saved copy.
4. Get the images: `docker login ghcr.io`, or stream them from staging with
   `docker save ... | ssh <vm> docker load`.
5. Restore without the Datadog agent, which would report as `env:staging`:
   ```bash
   set -a; . /opt/foks/backup.env; set +a
   COMPOSE_FILE=docker-compose.yml:docker-compose.override.yml \
     /opt/foks/backup/server-restore.sh latest --yes
   ```
6. Check it: every container running, the probe on 4430 serving the real
   certificate, and exact `count(*)` of the largest tables a little behind
   staging. `pg_stat_user_tables` reads 0 after a restore, since Postgres
   statistics aren't in a base backup.
7. Delete the VM. It holds the server's keys, the S3 key and the restic
   password.

## Tested

Run against the local restore drill, a copy of the stack, with restic 0.16.4
from Ubuntu 24.04:
- `server-backup.sh` took the drill server's backup, and the second night
  added 1.1 MiB.
- The drill then lost its volume, `keys/`, `conf/` and `.env`.
- `server-restore.sh latest --yes` rebuilt it from the snapshot alone: same
  merkle epoch, one signing key, and two queued pushes dropped.
- A client that had seen a newer epoch reported `server_diverged`. After
  the reset it loaded its account and memberships.

Drilled against staging's own backup on 2026-12-17, on a fresh cx23 in nbg1,
following "Restore drill" above:
- `server-restore.sh latest --yes` took 43 seconds from the bucket to a
  running stack: 1.9 GB basebackup, all patches already applied.
- Every service came up. The probe served staging's certificate, merkle
  epoch 1527 with one signing key.
- Exact row counts of the 19 largest tables were all slightly below
  staging's, consistent with the 40 minutes since the snapshot.
- The Sunday check (`READ_CHECK_DAY`, `--read-data-subset=10%`) ran on
  staging under the service's memory limits: it read back 10% of the
  repository in 25 seconds and found no errors.
