#!/usr/bin/env bash
# Restore a FOKS server host from a server-backup.sh snapshot.
#
#   server-restore.sh <snapshot id | latest> --yes
#
# DESTRUCTIVE: replaces the Postgres cluster with the snapshot's. Everything
# written after the snapshot is lost, and every client that saw a newer
# merkle root refuses the server until it resets (see the runbook printed at
# the end, and scripts/deploy/backup/README.md, "After a restore").
#
# Works on the old host and on a fresh one: a missing workdir, volume or
# image comes from the snapshot. The data goes back with the image tag it was
# written by, and patch-db runs with that tag's foks-tool; deploy a newer tag
# afterwards as usual.
#
# Environment: the same RESTIC_* and AWS_* as server-backup.sh
# (`set -a; . /opt/foks/backup.env; set +a`), and optionally:
#   WORKDIR               compose directory (default /opt/foks/workdir)
#   EXTRA_PATHS           as in server-backup.sh (default /opt/foks/push-relay)
#   CONF_DIR              config directory under WORKDIR (default conf-guest)
#   TOOL_IMAGE            foks-tool image (default: the snapshot's
#                         FOKS_SERVER_IMAGE with foks-server -> foks-tool)
#   TOOL_ENTRYPOINT       entrypoint for TOOL_IMAGE, when it is not foks-tool's
#   COMPOSE_NETWORK       (default <workdir basename>_default)
#   PUSH_RELAY_CONTAINER  stopped during the restore (default seco-push-relay)
#   HEALTH_PORT           TCP probe on 127.0.0.1 after start (default 4430;
#                         empty skips it)

set -euo pipefail

SNAP="${1:?usage: server-restore.sh <snapshot id | latest> --yes}"
[ "${2:-}" = "--yes" ] || { echo "refusing without --yes: this replaces the database" >&2; exit 2; }
: "${RESTIC_REPOSITORY:?RESTIC_REPOSITORY required}"
: "${RESTIC_PASSWORD_FILE:?RESTIC_PASSWORD_FILE required}"

WORKDIR="${WORKDIR:-/opt/foks/workdir}"
EXTRA_PATHS="${EXTRA_PATHS-/opt/foks/push-relay}"
CONF_DIR="${CONF_DIR:-conf-guest}"
PUSH_RELAY_CONTAINER="${PUSH_RELAY_CONTAINER-seco-push-relay}"
HEALTH_PORT="${HEALTH_PORT-4430}"
HEALTH_TIMEOUT_S="${HEALTH_TIMEOUT_S:-90}"
RESTORE_DIR="${RESTORE_DIR:-/opt/foks/restore-$(date -u +%Y%m%dT%H%M%SZ)}"

# Every FOKS database foks-tool patch-db knows about, as in server-deploy.sh.
# server/sql/schema_patches_test.go fails the build if a database with
# registered patches is missing here.
DBS=(server-config users beacon merkle-tree merkle-raft merkle-raft-archive queue-service realtime kv-store)

log()  { printf '[restore %s] %s\n' "$(date -u +%H:%M:%S)" "$*"; }
fail() { printf '[restore] FATAL: %s\n' "$*" >&2; exit 1; }

# ---------------------------------------------------------------------------
# 1. Fetch the snapshot.
# ---------------------------------------------------------------------------
log "restoring snapshot $SNAP into $RESTORE_DIR"
mkdir -p "$RESTORE_DIR"; chmod 700 "$RESTORE_DIR"
restic restore "$SNAP" --tag foks --target "$RESTORE_DIR" || fail "restic restore failed"
BASE=$(find "$RESTORE_DIR" -name base.tar -path '*spool*' | head -1)
[ -n "$BASE" ] || fail "no base.tar in the snapshot"
META="$(dirname "$BASE")/meta.txt"
meta() { grep -E "^$1=" "$META" | cut -d= -f2-; }
VOLUME=$(meta volume); PG_IMAGE=$(meta postgres_image); IMAGE=$(meta image)
[ -n "$VOLUME" ] && [ -n "$PG_IMAGE" ] || fail "meta.txt lacks volume or postgres_image"
TOOL_IMAGE="${TOOL_IMAGE:-${IMAGE/foks-server/foks-tool}}"
log "snapshot taken $(meta taken), image ${IMAGE}, volume ${VOLUME}"

# ---------------------------------------------------------------------------
# 2. Stop everything that writes. The push relay first: it would send wakes
#    for pushes the restored database no longer has.
# ---------------------------------------------------------------------------
if [ -n "$PUSH_RELAY_CONTAINER" ] && docker inspect "$PUSH_RELAY_CONTAINER" >/dev/null 2>&1; then
    log "stopping $PUSH_RELAY_CONTAINER"; docker stop "$PUSH_RELAY_CONTAINER" >/dev/null
fi
if [ -f "$WORKDIR/docker-compose.yml" ]; then
    log "stopping the stack"; (cd "$WORKDIR" && docker compose down)
fi

# ---------------------------------------------------------------------------
# 3. Files: the workdir and the extra paths, as they were at the snapshot.
#    Copied over what is there, so files added since stay.
# ---------------------------------------------------------------------------
# shellcheck disable=SC2086 # EXTRA_PATHS is a space-separated list
for p in "$WORKDIR" $EXTRA_PATHS; do
    [ -d "$RESTORE_DIR$p" ] || { log "snapshot has no $p, skipping"; continue; }
    mkdir -p "$p"; cp -a "$RESTORE_DIR$p/." "$p/"
done
cd "$WORKDIR"

# ---------------------------------------------------------------------------
# 4. The cluster: empty the volume and unpack the basebackup into it, with
#    the Postgres image that wrote it (its uid owns the files).
# ---------------------------------------------------------------------------
docker volume inspect "$VOLUME" >/dev/null 2>&1 || docker volume create "$VOLUME" >/dev/null
log "unpacking the basebackup into volume $VOLUME"
docker run --rm -v "$VOLUME:/data" -v "$(dirname "$BASE"):/b:ro" "$PG_IMAGE" sh -c '
    find /data -mindepth 1 -delete && tar xf /b/base.tar -C /data &&
    chown -R postgres:postgres /data && chmod 700 /data' || fail "unpacking failed"
docker compose up -d --wait postgresql || fail "postgresql did not come up"
PG=$(docker compose ps -q postgresql)
psql_rt() { docker exec -i -u postgres "$PG" psql -q -At -d "$1" -c "$2"; }

# ---------------------------------------------------------------------------
# 5. Patch every database (never init-db: that would mint a new identity).
# ---------------------------------------------------------------------------
COMPOSE_NETWORK="${COMPOSE_NETWORK:-$(basename "$WORKDIR")_default}"
run_patch() {
    local db="$1" out rc
    set +e
    # shellcheck disable=SC2086 # the entrypoint flag is optional
    out=$(docker run --rm --network "$COMPOSE_NETWORK" \
        -v "${WORKDIR}/${CONF_DIR}:/foks/conf:ro" -v "${WORKDIR}/keys:/foks/keys" \
        --env-file "${WORKDIR}/.env" ${TOOL_ENTRYPOINT:+--entrypoint "$TOOL_ENTRYPOINT"} \
        "$TOOL_IMAGE" patch-db --yes --config-path /foks/conf/foks.jsonnet --db "$db" 2>&1)
    rc=$?
    set -e
    [ $rc -eq 0 ] && { log "  $db: patched"; return 0; }
    # The same not-applicable cases server-deploy.sh accepts.
    local why
    why=$(grep -oE 'no patches to apply|no database found for type|database "foks_[a-z_]+" does not exist|SQLSTATE 3D000|invalid/empty kv shards config' <<<"$out" | head -1 || true)
    if [ -n "$why" ]; then
        log "  $db: skipped ($why)"; return 0
    fi
    echo "$out" >&2
    return $rc
}
log "patching databases with $TOOL_IMAGE"
for db in "${DBS[@]}"; do
    run_patch "$db" || fail "patch-db failed for db=$db"
done

# ---------------------------------------------------------------------------
# 6. Pushes queued or held at snapshot time are for messages clients have
#    already seen or will never see; sending them now would only confuse.
# ---------------------------------------------------------------------------
n=$(psql_rt foks_realtime "WITH u AS (UPDATE push_outbox SET status='failed', mtime=now()
     WHERE status IN ('queued','sending','held') RETURNING 1) SELECT count(*) FROM u")
log "dropped $n queued or held pushes"

# ---------------------------------------------------------------------------
# 7. Start, check, and say what clients need.
# ---------------------------------------------------------------------------
log "starting the stack"; docker compose up -d
if [ -n "$HEALTH_PORT" ]; then
    deadline=$(( $(date +%s) + HEALTH_TIMEOUT_S ))
    until (echo > "/dev/tcp/127.0.0.1/${HEALTH_PORT}") >/dev/null 2>&1; do
        [ "$(date +%s)" -lt "$deadline" ] || fail "nothing listening on 127.0.0.1:${HEALTH_PORT} after ${HEALTH_TIMEOUT_S}s"
        sleep 2
    done
fi
if [ -n "$PUSH_RELAY_CONTAINER" ] && docker inspect "$PUSH_RELAY_CONTAINER" >/dev/null 2>&1; then
    docker start "$PUSH_RELAY_CONTAINER" >/dev/null
fi

# A wrong merkle host key makes the signer silently add a second signing key,
# which every client would refuse. One row means the identity came back.
keys=$(psql_rt foks_merkle_tree "SELECT count(*) FROM merkle_signing_keys")
epno=$(psql_rt foks_merkle_tree "SELECT max(epno) FROM merkle_roots")
[ "$keys" = 1 ] || fail "merkle_signing_keys has $keys rows (want 1): the host keys don't match the data"
log "restore ok: merkle epoch ${epno}, one signing key; snapshot files kept in $RESTORE_DIR"
cat <<'EOF'

Next (scripts/deploy/backup/README.md, "After a restore"):
  - Tell users to restart the app. Any device that saw the server after the
    snapshot opens on "Moss's server has gone back in time"; they tap
    "Reset and reconnect". Messages and changes made after the snapshot are gone.
  - Restart every community daemon. It is a client too, but it starts from a
    fresh FOKS home each time, and its cursors live in team KV, which the
    restore rolled back with the messages.
  - Delete the restore directory above once the server is confirmed good:
    it holds the server's keys, unencrypted.
EOF
