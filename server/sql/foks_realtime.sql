/*
 * foks_realtime: chat / notifications / realtime push state.
 * Design: see chat-server-design.md (v0.1, 2026-05-21).
 *
 * Lives in its own DB. No FKs across to foks_users or foks_kv_store; IDs
 * (team_id, uid, party_id, etc.) are referenced by value only, same
 * convention as foks_kv_store.
 */

/*
 * app_id lets the same realtime fabric carry chat, CRDTs, notifications, etc.
 * Each (user, app) has its own inbox version stream.
 */
CREATE TYPE app_id AS ENUM('chat', 'crdt', 'notif');

/* shape of a stored message; informs server-side notification routing only */
CREATE TYPE msg_type AS ENUM(
    'text', 'edit', 'delete', 'reactji', 'attachment',
    'reply', 'system', 'join', 'leave'
);

/* kind of push notification queued for APNs/FCM */
CREATE TYPE notif_kind AS ENUM('msg', 'mention', 'read', 'system');

/* 'held' (fork-only, p7): written under a push hold; decided by the holder */
CREATE TYPE push_status AS ENUM('queued', 'sending', 'done', 'failed', 'held');

CREATE TYPE push_platform AS ENUM('apns', 'fcm');

/*
 * channel_set: one row for each (teamID X appID) pair. We'll keep track of sequential
 * versions to detect races in channel creations. Slightly annoying to do since the
 * server doesn't know channel names, and the PTK encrypting channels can of course 
 * rotate.
 */
CREATE TABLE channel_sets (
    short_host_id SMALLINT NOT NULL,
    parent_team_id BYTEA NOT NULL,
    app_id app_id NOT NULL,
    vers INTEGER NOT NULL,
    mtime TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(short_host_id, parent_team_id, app_id)
);

/*
 * At first, there are two tiers of channels: bottom and admin. For admin tier,
 * only admins and above can see the name of the channel. For bottom, anyone (including lowly bots)
 * can see the channel name. So a tier can have two "general" channels, one for *,
 * and one for admin+. Note that there can be finer granularity on channel descriptions
 * and channel data. But for channel names, we need to enforce this simplification so
 * that clients won't collide in generating channel names.
 */
CREATE TYPE channel_tier AS ENUM('bottom', 'admin');

/*
 * channels: every (team, app) pair has 1+ channels. channel_id is unique
 * across all teams. seqno CAS-increments on any metadata update (name, etc).
 * last_* fields are denormalized for inbox-snippet rendering.
 */
CREATE TABLE channels (
    short_host_id SMALLINT NOT NULL,
    channel_id BIGINT NOT NULL, /* random 63-bit; see ChatChannelID in chat.snowp */
    parent_team_id BYTEA NOT NULL,
    app_id app_id NOT NULL,
    channel_id_full BYTEA NOT NULL, /* an ID16 for what the channel is; top 8 bytes are channel_id */
    seqno INTEGER NOT NULL, /* metadata seqno; CAS on update */
    name_box BYTEA NOT NULL, /* PTK-encrypted channel name + structural variant */
    name_box_ptk_gen INTEGER NOT NULL, /* PTK gen used for name_box */
    tier channel_tier NOT NULL, /* see desc of channel_tier above */
    desc_box BYTEA, /* PTK-encrypted channel descriptio + structural variant */
    desc_box_ptk_gen INTEGER, /* PTK gen used for desc_box */
    read_role_type SMALLINT NOT NULL, /* read role of the data (not channel name) */
    read_role_viz_level SMALLINT NOT NULL,
    write_role_type SMALLINT NOT NULL,
    write_role_viz_level SMALLINT NOT NULL,
    last_msg_type msg_type,
    last_msg_seq BIGINT, /* max(seq) delivered; 0 if none */
    last_msg_id BYTEA, /* the ID of the last message delivered */
    last_sender_no INTEGER, /* -> channel_parties.party_no; NULL if no msg / server-authored */
    last_send_time TIMESTAMPTZ,
    ctime TIMESTAMPTZ NOT NULL,
    mtime TIMESTAMPTZ NOT NULL,
    updated_at_set_vers INTEGER NOT NULL, /* corresponds to channel_sets at time of update */
    /* Orthogonal to tier: additionally requires a channel_acl row. Declared
     * last to match the column order ADD COLUMN gives a patched database
     * (patches/foks_realtime/p5.sql), so a fresh and a migrated DB dump the
     * same. */
    private BOOLEAN NOT NULL DEFAULT false,
    /* FORK-ONLY (dm-handshake-over-rt): excluded from the push_outbox fan-out
     * on send; inbox-version wakes unaffected. Names are PTK-encrypted, so
     * this plaintext flag is the only way the send path can tell a control
     * channel (the app's `seco-` prefix) from conversation. Creation-time
     * only. Declared after `private` for the same reason `private` is
     * declared last -- it matches the order ADD COLUMN gives a patched
     * database (patches/foks_realtime/p6.sql, which runs after p5). */
    no_push BOOLEAN NOT NULL DEFAULT false,
    /* fork-only (p9): NULL = live. An archived channel is closed to new
     * activity and leaves the inbox, but keeps every row it had and STAYS in
     * the team's channel listing, which is what reserves its (encrypted) name.
     * Declared last, like the fork columns above it, so a fresh install's
     * column order matches what ADD COLUMN produces on a migrated database.
     * See docs/rt-channel-mutation.md. */
    archived_at TIMESTAMPTZ,
    PRIMARY KEY(short_host_id, channel_id)
);
/* no FK to teams (cross-DB); enforced at app layer */
CREATE INDEX channels_team_app_idx ON channels(short_host_id, parent_team_id, app_id);

/*
 * Allows clients to ask for all channels updated since a particular set version,
 * so it can get only the updates since last sync.
 */
CREATE INDEX channel_set_updates_idx ON channels(short_host_id, parent_team_id, updated_at_set_vers);

/*
 * channel_parties: per-channel dictionary that interns message senders into a
 * small ordinal, so the unbounded messages tables carry a 4-byte sender_no
 * instead of two wide EntityID columns. Mirrors the short_host_id pattern.
 *
 * A party is a user or a team (PartyID); party_id is always set. uid carries
 * the human attribution and equals party_id for ordinary user messages, or is
 * NULL for team/bot-authored. party_no is append-only and never reused, so a
 * message from someone who later leaves the channel still resolves.
 */
CREATE TABLE channel_parties (
    short_host_id SMALLINT NOT NULL,
    channel_id BIGINT NOT NULL,
    party_no INTEGER NOT NULL, /* per-channel ordinal; append-only */
    party_id BYTEA NOT NULL, /* user or team EntityID */
    uid BYTEA, /* human attribution; NULL for team/bot-authored */
    ctime TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(short_host_id, channel_id, party_no),
    UNIQUE(short_host_id, channel_id, party_id),
    FOREIGN KEY(short_host_id, channel_id) REFERENCES channels(short_host_id, channel_id)
);

/*
 * channel_acl: the authoritative membership table for private channels
 * (channels.private = true). See docs/rt-private-channel-acl.md.
 *
 * Deliberately NOT user_channels: that is denormalized delivery state which
 * lingers after a team leave, is self-healed by the late-join fan-in, and
 * doubles as per-user inbox prefs. Conflating "may read" with "is being
 * delivered to" is exactly the ambiguity that produces a silent, retroactive
 * privacy failure. The invariant the two share -- for a private channel the
 * set of user_channels rows equals the set of channel_acl rows -- is
 * maintained by grant/revoke/create and asserted by tests, not by a schema
 * constraint.
 *
 * A private channel is an ordinary channel of its tier that ADDITIONALLY
 * requires a row here. The guarantee is policy, not cryptography: every team
 * member at the channel's read role holds the key, so an ACL gap exposes the
 * channel's whole history, retroactively and silently. Every server path that
 * can return channel rows, message rows, or channel activity metadata must go
 * through realtime.authorizeChannel (or one of the two set-based predicates
 * that mirror it).
 */
CREATE TABLE channel_acl (
    short_host_id SMALLINT NOT NULL,
    channel_id BIGINT NOT NULL,
    uid BYTEA NOT NULL,
    /* 0 = member, 1 = owner (may grant/revoke). Constrained rather than merely
     * documented: the authorization code reads 1 as owner and treats anything
     * else as member, so an out-of-domain value written by a future writer or
     * a hand-run data repair would silently demote an owner rather than fail. */
    acl_role SMALLINT NOT NULL CHECK (acl_role IN (0, 1)),
    granted_by BYTEA NOT NULL, /* uid of the granter; audit trail, shown to members */
    ctime TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(short_host_id, channel_id, uid),
    FOREIGN KEY(short_host_id, channel_id) REFERENCES channels(short_host_id, channel_id)
);
/* "which private channels is this user in", for the set-based listing gate */
CREATE INDEX channel_acl_uid_idx ON channel_acl(short_host_id, uid);

/*
 * messages_enc: encrypted message log, one row per message.
 * (channel_id, seq) is monotonic per channel.
 */
CREATE TABLE messages_enc (
    short_host_id SMALLINT NOT NULL,
    channel_id BIGINT NOT NULL,
    seq BIGINT NOT NULL,
    msg_id BYTEA NOT NULL, /* 16-byte random msg id, assigned by clients */
    typ msg_type NOT NULL,
    msg_box BYTEA NOT NULL,
    ptk_gen INTEGER NOT NULL,
    role_type SMALLINT NOT NULL,
    viz_level SMALLINT NOT NULL,
    sender_no INTEGER NOT NULL, /* -> channel_parties.party_no */
    sent_at_time TIMESTAMPTZ NOT NULL, /* client-asserted */
    insert_time TIMESTAMPTZ NOT NULL, /* server-asserted */
    prev_msg_id BYTEA NOT NULL, /* previous msg id seen at time of send */
    prev_seq BIGINT NOT NULL, /* previous msg seq seen at time of send */
    PRIMARY KEY(short_host_id, channel_id, seq),
    FOREIGN KEY(short_host_id, channel_id) REFERENCES channels(short_host_id, channel_id),
    FOREIGN KEY(short_host_id, channel_id, sender_no) REFERENCES channel_parties(short_host_id, channel_id, party_no),
    /* Named explicitly because rtSend's idempotent replay path matches on
     * this exact name to detect a duplicate msg_id (see
     * server/realtime/messages.go); renaming it would silently disable that
     * path. It equals the name Postgres auto-generates for UNIQUE(msg_id), so
     * existing deployments already carry it. */
    CONSTRAINT messages_enc_msg_id_key UNIQUE(msg_id)
);

/*
 * messages_clear: plaintext messages the server is allowed to read (system
 * notices, join/leave records, etc.). Same shape as messages_enc, no PTK fields.
 */
CREATE TABLE messages_clear (
    short_host_id SMALLINT NOT NULL,
    channel_id BIGINT NOT NULL,
    seq BIGINT NOT NULL,
    typ msg_type NOT NULL,
    msg BYTEA NOT NULL,
    sender_no INTEGER, /* -> channel_parties.party_no; NULL for server-authored */
    sent_at_time TIMESTAMPTZ NOT NULL,
    insert_time TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(short_host_id, channel_id, seq),
    FOREIGN KEY(short_host_id, channel_id) REFERENCES channels(short_host_id, channel_id),
    FOREIGN KEY(short_host_id, channel_id, sender_no) REFERENCES channel_parties(short_host_id, channel_id, party_no)
);

/*
 * user_channels: denormalized fan-out-on-write view. One row per (user,
 * channel). Also serves as the channel-membership table for direct membership
 * (stage 1a). inbox_version is bumped to user_inbox.inbox_version on every
 * delivery into this channel for this user.
 *
 * app_id is denormalized from channels so the (uid, app_id, inbox_version)
 * index supports "what changed since" without joining.
 */
CREATE TABLE user_channels (
    short_host_id SMALLINT NOT NULL,
    channel_id BIGINT NOT NULL,
    uid BYTEA NOT NULL,
    app_id app_id NOT NULL,
    inbox_version BIGINT NOT NULL,
    last_msg_time TIMESTAMPTZ NOT NULL,
    earliest_msg_time TIMESTAMPTZ, /* server's lower bound on this user's reachable history */
    read_through BIGINT NOT NULL, /* max seq the user has read; 0 = unread */
    hidden BOOLEAN NOT NULL,
    muted BOOLEAN NOT NULL,
    ctime TIMESTAMPTZ NOT NULL,
    mtime TIMESTAMPTZ NOT NULL,
    /*
     * Fork-only (p10): max seq the user explicitly read (or sent). Declared
     * last, like the fork-only columns of `channels`, so a fresh install's
     * column order matches what ADD COLUMN produces on a migrated database.
     */
    explicit_read_through BIGINT NOT NULL DEFAULT 0,
    /*
     * Fork-only (p11): this row's user marked the channel as a 1:1 DM
     * (RTReadThroughArg.dm). Read receipts flow only where both rows are.
     */
    receipts BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY(short_host_id, channel_id, uid),
    FOREIGN KEY(short_host_id, channel_id) REFERENCES channels(short_host_id, channel_id)
);
/*
 * Hot index: drives the get_changed_threads inbox sync. UNIQUE enforces the
 * invariant that no two of a user's channel rows share an inbox version:
 * every version number is allocated by a serialized +1 bump of the user's
 * user_inbox row, and each allocation stamps exactly one user_channels row.
 * get_changed_threads' cursor pagination (since = highest version received,
 * LIMIT n) depends on this -- if a version could span rows, a page boundary
 * could split the group and the client would skip the remainder forever. Any
 * future batch writer (e.g., late-join backfill, issue #301) must allocate
 * one version per stamped row, and this index makes violations fail loudly.
 */
CREATE UNIQUE INDEX user_channels_inbox_idx ON user_channels(short_host_id, uid, app_id, inbox_version);

/*
 * user_inbox: per (user, app) global inbox version. Bumped on every
 * receive/read. Driver for client inbox sync.
 */
CREATE TABLE user_inbox (
    short_host_id SMALLINT NOT NULL,
    uid BYTEA NOT NULL,
    app_id app_id NOT NULL,
    inbox_version BIGINT NOT NULL,
    mtime TIMESTAMPTZ NOT NULL,
    /* Fork-only (p11): the user's Read receipts switch is off. */
    read_receipts_off BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY(short_host_id, uid, app_id)
);

/*
 * fanin_cursors: the persistent tier of the late-join fan-in's
 * reconciled-through cursor (issue #301). vers is the user_membership_vers
 * value (users DB) that the fan-in has successfully reconciled this (user,
 * app) through; it is written in the same transaction as the backfill it
 * describes. An in-memory tier (RTInboxHub) fronts it; this row is read only
 * when the memory tier misses (process restart, or an actual membership
 * change), and re-warms it. Soft state: deleting rows is always safe -- the
 * fan-in just re-reconciles from ground truth.
 */
CREATE TABLE fanin_cursors (
    short_host_id SMALLINT NOT NULL,
    uid BYTEA NOT NULL,
    app_id app_id NOT NULL,
    vers BIGINT NOT NULL,
    mtime TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(short_host_id, uid, app_id)
);

/*
 * push_outbox: ephemeral queue of pending push notifications. Drained by the
 * push server; rows pruned after send. May later be replaced by Redis.
 */
CREATE TABLE push_outbox (
    short_host_id SMALLINT NOT NULL,
    id BIGSERIAL NOT NULL,
    uid BYTEA NOT NULL,
    channel_id BIGINT NOT NULL,
    kind notif_kind NOT NULL,
    seq BIGINT, /* messages_enc.seq if applicable */
    data BYTEA, /* opaque, may be boxed */
    status push_status NOT NULL,
    ctime TIMESTAMPTZ NOT NULL,
    mtime TIMESTAMPTZ NOT NULL,
    /* fork-only (p12): random, per row; rtResolvePush turns it back into
     * (channel, seq) for the row's own recipient */
    handle BYTEA NOT NULL DEFAULT uuid_send(gen_random_uuid()),
    PRIMARY KEY(short_host_id, id)
);
CREATE UNIQUE INDEX push_outbox_handle_idx ON push_outbox(short_host_id, handle);
CREATE INDEX push_outbox_queue_idx ON push_outbox(status, ctime) WHERE status IN ('queued', 'sending');
CREATE INDEX push_outbox_user_idx ON push_outbox(short_host_id, uid, ctime);
/* fork-only (p8): the holder's release and hold-end scans */
CREATE INDEX push_outbox_held_idx ON push_outbox(short_host_id, channel_id, uid, seq) WHERE status = 'held';
/* fork-only (p10): settleReadPushes' per-user, per-channel lookups */
CREATE INDEX push_outbox_user_channel_idx ON push_outbox(short_host_id, uid, channel_id, seq);

/*
 * push_holds (fork-only, p8): delegated push release. At most one per
 * (team, app). While the holder is an active team member, a send into any
 * channel of the team the holder can read writes 'held' push rows, which only
 * the holder decides. Placing/clearing needs team admin.
 */
CREATE TABLE push_holds (
    short_host_id SMALLINT NOT NULL,
    team_id BYTEA NOT NULL,
    app_id app_id NOT NULL,
    holder_uid BYTEA NOT NULL,
    ctime TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(short_host_id, team_id, app_id)
);

/*
 * push_tokens: APNs/FCM tokens registered per device. enabled honors the
 * user's notification-settings toggles. background says that the device's app
 * handles silent invite pushes, whatever enabled says (p13).
 */
CREATE TABLE push_tokens (
    short_host_id SMALLINT NOT NULL,
    uid BYTEA NOT NULL,
    device_verify_key BYTEA NOT NULL,
    platform push_platform NOT NULL,
    token BYTEA NOT NULL,
    enabled BOOLEAN NOT NULL,
    ctime TIMESTAMPTZ NOT NULL,
    mtime TIMESTAMPTZ NOT NULL,
    background BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY(short_host_id, uid, device_verify_key)
);
CREATE INDEX push_tokens_user_idx ON push_tokens(short_host_id, uid) WHERE enabled = true;

CREATE TABLE schema_patches (
    id INTEGER NOT NULL PRIMARY KEY,
    ctime TIMESTAMPTZ NOT NULL
);
INSERT INTO schema_patches (id, ctime) VALUES (1, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (2, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (3, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (4, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (5, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (6, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (7, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (8, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (9, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (10, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (11, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (12, NOW());
INSERT INTO schema_patches (id, ctime) VALUES (13, NOW());
