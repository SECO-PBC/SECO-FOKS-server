/*
 * Silent invite pushes (fork-only; silent-invite-push in SECO-FOKS).
 *
 * background marks a device whose app handles a silent invite push: SECO's
 * relay sends it one when somebody answers the member's invitation, also when
 * notifications are off (enabled=false). Existing rows start without it; the
 * app sets it at its next start.
 */
ALTER TABLE push_tokens ADD COLUMN background BOOLEAN NOT NULL DEFAULT false;
