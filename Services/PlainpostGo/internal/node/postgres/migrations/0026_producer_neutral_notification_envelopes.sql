-- Notification envelopes are a clean-break wire contract. Legacy rows cannot
-- be interpreted under the producer-neutral PPN2 coordinates, so drain them
-- before adding the required producer assignment fields.
DELETE FROM node_notification_envelopes;
DELETE FROM node_notification_publication_recipients;
DELETE FROM node_notification_publications;

ALTER TABLE node_notification_envelopes
    RENAME COLUMN node_id TO producer_device_id;

ALTER TABLE node_notification_envelopes
    ADD COLUMN logical_mailbox_id BYTEA NOT NULL
        CHECK (octet_length(logical_mailbox_id) = 32 AND logical_mailbox_id <> decode(repeat('00', 32), 'hex')),
    ADD COLUMN producer_generation BIGINT NOT NULL
        CHECK (producer_generation > 0);
