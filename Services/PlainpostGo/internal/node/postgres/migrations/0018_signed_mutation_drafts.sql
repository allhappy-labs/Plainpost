-- Signed Client API mutation recovery states and immutable signer coordinates.
-- Existing 0009 guards remain historical; this forward migration narrows only
-- new state/corruption paths and intentionally preserves legacy NULL/NULL rows.

-- Provider generations cannot be reconstructed from today's active mailbox:
-- doing so would invent authority for a historical raw UID. Before adding any
-- new columns or constraints, stop this upgrade if a legacy logical receipt
-- could still reach recovery/provider work without exact source or Move-target
-- generations. Settled receipts remain historical evidence only below.
DO $$
BEGIN
  IF EXISTS (
    SELECT 1
    FROM node_operations
    WHERE logical_mailbox IS NOT NULL
      AND (state IN ('pending','executing','reconciling') OR (state='delivery_uncertain' AND reconciled=false))
      AND (evidence_kind='membership' OR operation_kind='move')
  ) THEN
    RAISE EXCEPTION 'unresolved legacy provider-generation receipt blocks signed mutation upgrade' USING ERRCODE='23514';
  END IF;
END
$$;

ALTER TABLE node_drafts
  DROP CONSTRAINT node_drafts_provider_sync_state,
  ADD CONSTRAINT node_drafts_provider_sync_state CHECK (provider_sync_state IN ('local','append_pending','appended','delete_pending','deleted','reconciling','send_pending','send_uncertain'));

-- A signed draft action records its ownership evidence on the durable child
-- receipt, not on the mutable draft. Child recording intentionally precedes
-- draft preparation, so no foreign key can require a new draft row to exist
-- yet. The closed shape plus immutable trigger make this an exact recovery
-- join rather than a caller-controlled provider route.
ALTER TABLE node_operations
  ADD COLUMN provider_epoch NUMERIC(20,0),
  ADD COLUMN move_target_provider_mailbox_id TEXT,
  ADD COLUMN move_target_provider_epoch NUMERIC(20,0),
  ADD COLUMN draft_id TEXT,
  ADD COLUMN draft_action TEXT,
  ADD COLUMN draft_expected_revision NUMERIC(20,0),
  ADD COLUMN draft_append_provider_mailbox_id TEXT,
  ADD COLUMN draft_append_provider_epoch NUMERIC(20,0);

-- The legacy 0009 identity shape predates provider-generation fences. A
-- settled unsigned historical record can remain exact without invented fields;
-- any new signed receipt retains every UID namespace's immutable local
-- generation. The preflight above ensures the compatibility branch can never
-- become a recovery/provider-I/O admission path.
ALTER TABLE node_operations
  DROP CONSTRAINT node_operations_identity_shape,
  DROP CONSTRAINT node_operations_recovery_evidence_shape,
  ADD CONSTRAINT node_operations_identity_shape CHECK (COALESCE(
    (logical_mailbox IS NULL
      AND authority_epoch IS NULL
      AND operation_kind IS NULL
      AND canonical_bytes IS NULL
      AND evidence_kind IS NULL
      AND message_id IS NULL
      AND provider_mailbox_id IS NULL
      AND provider_epoch IS NULL
      AND raw_id IS NULL
      AND move_target_provider_mailbox_id IS NULL
      AND move_target_provider_epoch IS NULL)
    OR
    (logical_mailbox IS NOT NULL
      AND authority_epoch IS NOT NULL
      AND operation_kind IS NOT NULL
      AND canonical_bytes IS NOT NULL
      AND (
        (evidence_kind = 'message_id'
          AND node_valid_recovery_message_id(message_id)
          AND provider_mailbox_id IS NULL
          AND provider_epoch IS NULL
          AND raw_id IS NULL)
        OR
        (evidence_kind = 'membership'
          AND message_id IS NULL
          AND octet_length(provider_mailbox_id) BETWEEN 1 AND 512
          AND provider_epoch BETWEEN 1 AND 18446744073709551615
          AND octet_length(raw_id) BETWEEN 1 AND 512)
        OR
        (signer_device_id IS NULL
          AND signer_trust_epoch IS NULL
          AND state IN ('applied','rejected','conflicted','delivery_uncertain')
          AND (state <> 'delivery_uncertain' OR reconciled)
          AND provider_epoch IS NULL
          AND move_target_provider_mailbox_id IS NULL
          AND move_target_provider_epoch IS NULL
          AND draft_id IS NULL
          AND draft_action IS NULL
          AND draft_expected_revision IS NULL
          AND draft_append_provider_mailbox_id IS NULL
          AND draft_append_provider_epoch IS NULL
          AND (
            (evidence_kind = 'message_id'
              AND node_valid_recovery_message_id(message_id)
              AND provider_mailbox_id IS NULL
              AND raw_id IS NULL)
            OR
            (evidence_kind = 'membership'
              AND message_id IS NULL
              AND octet_length(provider_mailbox_id) BETWEEN 1 AND 512
              AND octet_length(raw_id) BETWEEN 1 AND 512)
          ))
      ))
  , false)),
  ADD CONSTRAINT node_operations_recovery_evidence_shape CHECK (COALESCE(
    (evidence_kind IS NULL AND message_id IS NULL AND provider_mailbox_id IS NULL AND provider_epoch IS NULL AND raw_id IS NULL)
    OR (evidence_kind = 'message_id' AND node_valid_recovery_message_id(message_id) AND provider_mailbox_id IS NULL AND provider_epoch IS NULL AND raw_id IS NULL)
    OR (evidence_kind = 'membership' AND message_id IS NULL AND octet_length(provider_mailbox_id) BETWEEN 1 AND 512 AND provider_epoch BETWEEN 1 AND 18446744073709551615 AND octet_length(raw_id) BETWEEN 1 AND 512)
    OR (logical_mailbox IS NOT NULL
      AND signer_device_id IS NULL
      AND signer_trust_epoch IS NULL
      AND state IN ('applied','rejected','conflicted','delivery_uncertain')
      AND (state <> 'delivery_uncertain' OR reconciled)
      AND provider_epoch IS NULL
      AND move_target_provider_mailbox_id IS NULL
      AND move_target_provider_epoch IS NULL
      AND draft_id IS NULL
      AND draft_action IS NULL
      AND draft_expected_revision IS NULL
      AND draft_append_provider_mailbox_id IS NULL
      AND draft_append_provider_epoch IS NULL
      AND evidence_kind = 'membership'
      AND message_id IS NULL
      AND octet_length(provider_mailbox_id) BETWEEN 1 AND 512
      AND octet_length(raw_id) BETWEEN 1 AND 512)
  , false)),
  ADD CONSTRAINT node_operations_move_target_shape CHECK (COALESCE(
    (operation_kind IS NULL
      AND move_target_provider_mailbox_id IS NULL
      AND move_target_provider_epoch IS NULL)
    OR
    (operation_kind = 'move'
      AND octet_length(move_target_provider_mailbox_id) BETWEEN 1 AND 512
      AND move_target_provider_epoch BETWEEN 1 AND 18446744073709551615)
    OR
    (operation_kind = 'move'
      AND logical_mailbox IS NOT NULL
      AND signer_device_id IS NULL
      AND signer_trust_epoch IS NULL
      AND state IN ('applied','rejected','conflicted','delivery_uncertain')
      AND (state <> 'delivery_uncertain' OR reconciled)
      AND provider_epoch IS NULL
      AND move_target_provider_mailbox_id IS NULL
      AND move_target_provider_epoch IS NULL
      AND draft_id IS NULL
      AND draft_action IS NULL
      AND draft_expected_revision IS NULL
      AND draft_append_provider_mailbox_id IS NULL
      AND draft_append_provider_epoch IS NULL)
    OR
    (operation_kind IS NOT NULL
      AND operation_kind <> 'move'
      AND move_target_provider_mailbox_id IS NULL
      AND move_target_provider_epoch IS NULL)
  , false));

-- Keep the forward provider-generation fields immutable even though 0009's
-- historical transition guard intentionally cannot name columns introduced
-- after it. Lock ordering in repository code is logical mailbox -> child ->
-- provider rows; this trigger only rejects direct corruption.
CREATE OR REPLACE FUNCTION node_operation_provider_generation_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.logical_mailbox IS NOT NULL
       AND (NEW.evidence_kind='membership' OR NEW.operation_kind='move')
       AND (NEW.provider_epoch IS NULL OR (NEW.operation_kind='move' AND (NEW.move_target_provider_mailbox_id IS NULL OR NEW.move_target_provider_epoch IS NULL))) THEN
      RAISE EXCEPTION 'new logical operation cannot omit provider generation evidence' USING ERRCODE='23514';
    END IF;
    IF NEW.logical_mailbox IS NULL AND (
      NEW.provider_epoch IS NOT NULL
      OR NEW.move_target_provider_mailbox_id IS NOT NULL
      OR NEW.move_target_provider_epoch IS NOT NULL
    ) THEN
      RAISE EXCEPTION 'legacy operation cannot carry provider generation evidence' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.logical_mailbox IS NULL AND (
    NEW.provider_epoch IS NOT NULL
    OR NEW.move_target_provider_mailbox_id IS NOT NULL
    OR NEW.move_target_provider_epoch IS NOT NULL
  ) THEN
    RAISE EXCEPTION 'legacy operation cannot gain provider generation evidence' USING ERRCODE='23514';
  END IF;
  IF NEW.logical_mailbox IS NOT NULL AND (
    NEW.provider_epoch IS DISTINCT FROM OLD.provider_epoch
    OR NEW.move_target_provider_mailbox_id IS DISTINCT FROM OLD.move_target_provider_mailbox_id
    OR NEW.move_target_provider_epoch IS DISTINCT FROM OLD.move_target_provider_epoch
  ) THEN
    RAISE EXCEPTION 'provider generation evidence is immutable' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END
$$;

CREATE TRIGGER node_operation_provider_generation_immutable_guard
  BEFORE INSERT OR UPDATE ON node_operations
  FOR EACH ROW EXECUTE FUNCTION node_operation_provider_generation_immutable_guard();

ALTER TABLE node_operations
  ADD CONSTRAINT node_operations_draft_child_shape CHECK (COALESCE(
    (draft_id IS NULL
      AND draft_action IS NULL
      AND draft_expected_revision IS NULL
      AND draft_append_provider_mailbox_id IS NULL
      AND draft_append_provider_epoch IS NULL)
    OR
    (logical_mailbox IS NOT NULL
      AND signer_device_id IS NOT NULL
      AND signer_trust_epoch BETWEEN 1 AND 18446744073709551615
      AND octet_length(draft_id) BETWEEN 1 AND 512
      AND (
        (draft_action = 'save'
          AND operation_kind = 'append'
          AND evidence_kind = 'message_id'
          AND draft_expected_revision BETWEEN 0 AND 18446744073709551613
          AND octet_length(draft_append_provider_mailbox_id) BETWEEN 1 AND 512
          AND draft_append_provider_epoch BETWEEN 1 AND 18446744073709551615)
        OR
        (draft_action = 'delete'
          AND operation_kind = 'delete'
          AND evidence_kind = 'membership'
          AND draft_expected_revision BETWEEN 1 AND 18446744073709551613
          AND draft_append_provider_mailbox_id IS NULL
          AND draft_append_provider_epoch IS NULL)
        OR
        (draft_action = 'send'
          AND operation_kind = 'submit'
          AND evidence_kind = 'message_id'
          AND draft_expected_revision BETWEEN 1 AND 18446744073709551612
          AND draft_append_provider_mailbox_id IS NULL
          AND draft_append_provider_epoch IS NULL)
      ))
  , false));

CREATE UNIQUE INDEX node_operations_one_active_draft_child
  ON node_operations(account_id,draft_id)
  WHERE draft_id IS NOT NULL
    AND (state IN ('pending','executing','reconciling') OR (state='delivery_uncertain' AND reconciled=false));

CREATE OR REPLACE FUNCTION node_operation_draft_child_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.logical_mailbox IS NULL AND (
      NEW.draft_id IS NOT NULL
      OR NEW.draft_action IS NOT NULL
      OR NEW.draft_expected_revision IS NOT NULL
      OR NEW.draft_append_provider_mailbox_id IS NOT NULL
      OR NEW.draft_append_provider_epoch IS NOT NULL
    ) THEN
      RAISE EXCEPTION 'legacy operation cannot carry draft child evidence' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.draft_id IS DISTINCT FROM OLD.draft_id
      OR NEW.draft_action IS DISTINCT FROM OLD.draft_action
      OR NEW.draft_expected_revision IS DISTINCT FROM OLD.draft_expected_revision
      OR NEW.draft_append_provider_mailbox_id IS DISTINCT FROM OLD.draft_append_provider_mailbox_id
      OR NEW.draft_append_provider_epoch IS DISTINCT FROM OLD.draft_append_provider_epoch THEN
    RAISE EXCEPTION 'draft child evidence is immutable' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END
$$;

CREATE TRIGGER node_operation_draft_child_immutable_guard
  BEFORE INSERT OR UPDATE ON node_operations
  FOR EACH ROW EXECUTE FUNCTION node_operation_draft_child_immutable_guard();

CREATE OR REPLACE FUNCTION node_operation_signer_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.signer_device_id IS NOT NULL
     AND (NEW.signer_device_id IS DISTINCT FROM OLD.signer_device_id
          OR NEW.signer_trust_epoch IS DISTINCT FROM OLD.signer_trust_epoch) THEN
    RAISE EXCEPTION 'signed operation signer coordinates are immutable' USING ERRCODE='23514';
  END IF;
  IF OLD.signer_device_id IS NULL
     AND (NEW.signer_device_id IS NOT NULL OR NEW.signer_trust_epoch IS NOT NULL) THEN
    RAISE EXCEPTION 'legacy operation signer coordinates cannot be added later' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END
$$;

CREATE TRIGGER node_operation_signer_immutable_guard
  BEFORE UPDATE ON node_operations
  FOR EACH ROW EXECUTE FUNCTION node_operation_signer_immutable_guard();
