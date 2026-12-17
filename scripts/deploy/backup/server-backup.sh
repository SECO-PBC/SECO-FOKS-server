#!/usr/bin/env bash
# Nightly backup of a FOKS server host. Run by foks-backup.service (systemd
# timer); safe to run by hand. See scripts/deploy/backup/README.md.
#
# What a restore needs, and so what this takes (found in a restore drill):
#   - ONE consistent snapshot of the whole Postgres cluster. The FOKS
#     databases reference each other (merkle_raft's batch counter, the
#     merkle_tree bookkeeping and users.merkle_work_queue must agree), so a
#     per-database pg_dump is not enough. pg_basebackup gives one snapshot.
#   - The workdir: keys/ (host keys, and the entrypoint's bootstrap marker),
#     conf-guest/ (enc_keys decrypts every certificate stored in the
#     database: without it there is no TLS), .env (the image tag the data
#     belongs to), the compose files.
#   - The push relay's directory (its APNs key).
#
# restic encrypts all of it on this host, deduplicates it against earlier
# snapshots and uploads it, then prunes to the retention below. The
# basebackup is an uncompressed tar on purpose: compressed, restic could not
# deduplicate one night's against the next.
#
# Environment (systemd loads it from /opt/foks/backup.env):
#   RESTIC_REPOSITORY, RESTIC_PASSWORD_FILE, AWS_ACCESS_KEY_ID,
#   AWS_SECRET_ACCESS_KEY  required
#   WORKDIR       compose directory (default /opt/foks/workdir)
#   EXTRA_PATHS   more directories to keep, space-separated
#                 (default /opt/foks/push-relay)
#   SPOOL         scratch space for the basebackup (default /opt/foks/backups/spool)
#   KEEP_DAILY, KEEP_WEEKLY  retention (default 7 and 4)
#   READ_CHECK_DAY  ISO weekday (1 Monday .. 7 Sunday, UTC) on which the check
#                   also downloads and decrypts READ_CHECK_SUBSET of the
#                   repository's data (default 7 and 10%). Every night's check
#                   reads only the index and structure; this catches data that
#                   rotted in the bucket. Empty disables it.
#
# If .env has DD_API_KEY, the result goes to Datadog as an event tagged
# `backup` and `backup_result:ok` or `backup_result:failed`, and as gauges for
# the backup dashboard: foks.backup.success (1 or 0), .duration_seconds,
# .basebackup_bytes, .added_bytes (new data restic uploaded), .repo_bytes and
# .snapshots. The monitor on foks.backup.success alerts on a failure and on no
# data, which is what catches a backup that stopped running.

set -euo pipefail

: "${RESTIC_REPOSITORY:?RESTIC_REPOSITORY required}"
: "${RESTIC_PASSWORD_FILE:?RESTIC_PASSWORD_FILE required}"

WORKDIR="${WORKDIR:-/opt/foks/workdir}"
EXTRA_PATHS="${EXTRA_PATHS-/opt/foks/push-relay}"
SPOOL="${SPOOL:-/opt/foks/backups/spool}"
KEEP_DAILY="${KEEP_DAILY:-7}"
KEEP_WEEKLY="${KEEP_WEEKLY:-4}"
READ_CHECK_DAY="${READ_CHECK_DAY-7}"
READ_CHECK_SUBSET="${READ_CHECK_SUBSET:-10%}"
ENV_FILE="${WORKDIR}/.env"

log() { printf '[backup %s] %s\n' "$(date -u +%H:%M:%S)" "$*"; }
FAIL_REASON=""
fail() { FAIL_REASON="$*"; printf '[backup] FATAL: %s\n' "$*" >&2; exit 1; }

[ -f "$ENV_FILE" ] || fail ".env not found: $ENV_FILE"
cd "$WORKDIR"

# ---------------------------------------------------------------------------
# Datadog result event (best-effort: a Datadog error never fails a backup).
# Same transport as server-deploy.sh's deploy markers: the v2 events API on
# the event-management-intake host, because this org has v1 turned off.
# ---------------------------------------------------------------------------
env_val() { grep -E "^$1=" "$ENV_FILE" | tail -1 | cut -d= -f2- | tr -d "\"'"; }
DD_API_KEY_VAL=$(env_val DD_API_KEY || true)
DD_SITE_VAL=$(env_val DD_SITE || true); DD_SITE_VAL="${DD_SITE_VAL:-datadoghq.com}"
DD_ENV_VAL=$(env_val DD_ENV || true);   DD_ENV_VAL="${DD_ENV_VAL:-staging}"
json_str() { printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' | tr '\n' ' '; }

dd_event() { # dd_event <ok|failed> <title> <message>
    [ -n "$DD_API_KEY_VAL" ] || return 0
    local status=ok body resp
    [ "$1" = ok ] || status=error
    body=$(printf '{"data":{"type":"event","attributes":{"category":"alert","title":"%s","message":"%s","tags":["backup","backup_result:%s","env:%s","service:foks-server"],"attributes":{"status":"%s","priority":"5"}}}}' \
        "$(json_str "$2")" "$(json_str "$3")" "$1" "$DD_ENV_VAL" "$status")
    resp=$(curl -sS --max-time 10 -w '\nHTTP %{http_code}' -X POST \
        "https://event-management-intake.${DD_SITE_VAL}/api/v2/events" \
        -H @<(printf 'DD-API-KEY: %s\n' "$DD_API_KEY_VAL") -H "Content-Type: application/json" \
        -d "$body" 2>&1) || true
    if grep -qE '^HTTP 2[0-9][0-9]$' <<<"$(tail -1 <<<"$resp")"; then
        log "datadog event sent: backup_result:$1"
    else
        log "warning: could not send datadog event: $(printf '%s' "$resp" | tr '\n' ' ' | cut -c1-300)"
    fi
}

# dd_metrics <1|0>: one point per gauge whose value this run got to measure.
START=$(date +%s)
BASE_BYTES=""; ADDED_BYTES=""; REPO_BYTES=""; SNAPSHOTS=""
dd_metrics() {
    [ -n "$DD_API_KEY_VAL" ] || return 0
    local now series="" name val resp
    now=$(date +%s)
    for pair in "success:$1" "duration_seconds:$((now - START))" "basebackup_bytes:$BASE_BYTES" \
                "added_bytes:$ADDED_BYTES" "repo_bytes:$REPO_BYTES" "snapshots:$SNAPSHOTS"; do
        name=${pair%%:*}; val=${pair#*:}
        [ -n "$val" ] || continue
        series+="${series:+,}{\"metric\":\"foks.backup.${name}\",\"type\":3,\"points\":[{\"timestamp\":${now},\"value\":${val}}],\"tags\":[\"env:${DD_ENV_VAL}\",\"service:foks-server\"]}"
    done
    resp=$(curl -sS --max-time 10 -w '\nHTTP %{http_code}' -X POST "https://api.${DD_SITE_VAL}/api/v2/series" \
        -H @<(printf 'DD-API-KEY: %s\n' "$DD_API_KEY_VAL") -H "Content-Type: application/json" \
        -d "{\"series\":[${series}]}" 2>&1) || true
    if grep -qE '^HTTP 2[0-9][0-9]$' <<<"$(tail -1 <<<"$resp")"; then
        log "datadog metrics sent"
    else
        log "warning: could not send datadog metrics: $(printf '%s' "$resp" | tr '\n' ' ' | cut -c1-300)"
    fi
}

DONE=0
on_exit() {
    local rc=$?
    rm -rf "$SPOOL"
    if [ "$DONE" -ne 1 ]; then
        dd_metrics 0
        dd_event failed "Backup failed: foks-server (${DD_ENV_VAL})" \
            "${FAIL_REASON:-backup script exited with code $rc}"
    fi
    exit "$rc"
}
trap on_exit EXIT

# ---------------------------------------------------------------------------
# 1. The repository must already exist. Never create it here: its password
#    has to be stored off this host first, or the backups can't be read
#    after losing it (README, "One-time setup").
# ---------------------------------------------------------------------------
restic cat config >/dev/null 2>&1 || fail "restic repository not reachable or not initialized: $RESTIC_REPOSITORY"

# ---------------------------------------------------------------------------
# 2. One consistent snapshot of the cluster, WAL included (-X fetch), as a
#    plain tar on stdout. The postgres role over the container's local
#    socket needs no password (pg_hba trusts local replication).
# ---------------------------------------------------------------------------
PG=$(docker compose ps -q postgresql)
[ -n "$PG" ] || fail "postgresql container not running"
rm -rf "$SPOOL"; mkdir -p "$SPOOL"; chmod 700 "$SPOOL"
log "pg_basebackup"
docker exec -u postgres "$PG" pg_basebackup -D - -Ft -X fetch > "$SPOOL/base.tar" \
    || fail "pg_basebackup failed"
tar tf "$SPOOL/base.tar" backup_label >/dev/null 2>&1 || fail "basebackup has no backup_label"
{
    echo "taken=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    echo "image=$(env_val FOKS_SERVER_IMAGE || true)"
    echo "postgres_image=$(docker inspect -f '{{.Config.Image}}' "$PG")"
    echo "volume=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/postgresql/data"}}{{.Name}}{{end}}{{end}}' "$PG")"
} > "$SPOOL/meta.txt"
BASE_BYTES=$(stat -c %s "$SPOOL/base.tar")
log "basebackup: $(du -h "$SPOOL/base.tar" | cut -f1)"

# ---------------------------------------------------------------------------
# 3. Upload, prune, check.
# ---------------------------------------------------------------------------
log "restic backup"
# shellcheck disable=SC2086 # EXTRA_PATHS is a space-separated list
restic backup --json --tag foks --exclude "$WORKDIR/tmp" "$SPOOL" "$WORKDIR" $EXTRA_PATHS \
    > "$SPOOL.restic.json" || fail "restic backup failed"
summary=$(grep '"message_type":"summary"' "$SPOOL.restic.json" | tail -1); rm -f "$SPOOL.restic.json"
ADDED_BYTES=$(grep -o '"data_added":[0-9]*' <<<"$summary" | cut -d: -f2)
SNAP=$(grep -o '"snapshot_id":"[^"]*"' <<<"$summary" | cut -d'"' -f4 | cut -c1-8)
log "restic forget (keep ${KEEP_DAILY} daily, ${KEEP_WEEKLY} weekly)"
restic forget --tag foks --keep-daily "$KEEP_DAILY" --keep-weekly "$KEEP_WEEKLY" --prune \
    || fail "restic forget failed"
if [ -n "$READ_CHECK_DAY" ] && [ "$(date -u +%u)" = "$READ_CHECK_DAY" ]; then
    log "restic check, reading back ${READ_CHECK_SUBSET} of the data"
    restic check --read-data-subset="$READ_CHECK_SUBSET" || fail "restic check (reading ${READ_CHECK_SUBSET} of the data) failed"
else
    restic check || fail "restic check failed"
fi
REPO_BYTES=$(restic stats --json --mode raw-data | grep -o '"total_size":[0-9]*' | cut -d: -f2)
SNAPSHOTS=$(restic snapshots --json --tag foks | grep -o '"short_id"' | wc -l)

log "backup ok: snapshot ${SNAP}, added ${ADDED_BYTES} bytes, repository ${REPO_BYTES} bytes in ${SNAPSHOTS} snapshots"
DONE=1
dd_metrics 1
dd_event ok "Backup finished: foks-server (${DD_ENV_VAL})" "restic snapshot ${SNAP}"
