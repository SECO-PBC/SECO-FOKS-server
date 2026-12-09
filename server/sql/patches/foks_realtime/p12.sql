/*
 * Push handles (fork-only; push-event-handle in SECO-FOKS).
 *
 * Every push_outbox row gets 16 random bytes. The relay sends a message
 * wake's and a read push's handle in place of anything that names a channel
 * or a message, and the recipient's device turns it back into the row's
 * channel and seq with rtResolvePush. Each recipient's row has its own
 * handle, so Apple cannot link the pushes of one message to each other.
 *
 * A volatile default is evaluated once per row, so the rows already in the
 * table get distinct handles too, and none of the insert paths changes.
 */
ALTER TABLE push_outbox ADD COLUMN handle BYTEA NOT NULL DEFAULT uuid_send(gen_random_uuid());
CREATE UNIQUE INDEX push_outbox_handle_idx ON push_outbox(short_host_id, handle);
