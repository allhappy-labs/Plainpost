-- A filesystem backend has no version token. Keep a durable receipt bit so
-- publication cannot become available before the backend acknowledgement.
ALTER TABLE node_attachment_blobs
  ADD COLUMN backend_receipt_recorded BOOLEAN NOT NULL DEFAULT true;

ALTER TABLE node_attachment_blobs
  ADD CONSTRAINT node_attachment_backend_receipt_state CHECK (
    state <> 'available' OR backend_receipt_recorded
  ) NOT VALID;

ALTER TABLE node_attachment_blobs
  VALIDATE CONSTRAINT node_attachment_backend_receipt_state;

ALTER TABLE node_attachment_blobs
  ALTER COLUMN backend_receipt_recorded SET DEFAULT false;

UPDATE node_attachment_blobs
SET backend_receipt_recorded = false
WHERE state = 'publishing'
  AND backend_version = '';
