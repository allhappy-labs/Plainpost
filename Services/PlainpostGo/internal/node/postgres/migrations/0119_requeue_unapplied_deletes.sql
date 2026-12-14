-- plainpost:expand
-- A delete whose answer was lost (the command may have reached the mail
-- server) sat in "reconciling" until its window passed and then ended
-- conflicted, as a move did before 0117 (NS-2). The Node now reads its own
-- copy of the folder at an authoritative checkpoint: the message gone from it
-- means the delete happened; still there means it did not, and the delete
-- goes back to pending, which the guard has to admit for a delete as it does
-- for a move. Everything else in the guard is 0117's.
CREATE OR REPLACE FUNCTION node_operation_transition_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    -- An import's insert (plainpost_restore_tenant_rows): the marker
    -- names this row's tenant and the inserting role owns the table.
    IF coalesce(current_setting('plainpost.tenant_restore', true), '') = NEW.tenant_id::text
       AND EXISTS (SELECT 1 FROM pg_catalog.pg_class c WHERE c.oid = TG_RELID AND pg_catalog.pg_has_role(current_user, c.relowner, 'MEMBER')) THEN
      RETURN NEW;
    END IF;
    IF NEW.logical_mailbox IS NULL AND (NEW.authority_epoch IS NOT NULL OR NEW.operation_kind IS NOT NULL OR (NEW.canonical_bytes IS NOT NULL OR NEW.canonical_sealed IS NOT NULL) OR NEW.evidence_kind IS NOT NULL OR NEW.message_id IS NOT NULL OR NEW.provider_mailbox_id IS NOT NULL OR NEW.raw_id IS NOT NULL) THEN
      RAISE EXCEPTION 'invalid legacy operation insertion' USING ERRCODE='23514';
    END IF;
    IF NEW.logical_mailbox IS NOT NULL AND (NEW.authority_epoch IS NULL OR NEW.operation_kind IS NULL OR (NEW.canonical_bytes IS NULL AND NEW.canonical_sealed IS NULL) OR NEW.state <> 'pending' OR NEW.reconciled OR octet_length(NEW.result) <> 0 OR NEW.attempt <> 0 OR NEW.lease_owner IS NOT NULL OR NEW.provider_started_at IS NOT NULL OR NEW.reconciliation_started_at IS NOT NULL OR NEW.evidence_kind IS NULL OR NEW.provider_reference IS NOT NULL OR NEW.sent_copy_state IS NOT NULL OR NEW.retry_disposition IS NOT NULL) THEN
      RAISE EXCEPTION 'invalid continuous sync operation insertion' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;

  -- Sealing a stored operation (0077) moves canonical_bytes into
  -- canonical_sealed and changes nothing else, in any state. Resealing it
  -- under another key version (the content backfill after a key change)
  -- replaces canonical_sealed with an envelope of a different version and
  -- changes nothing else. These are the only changes either column may make;
  -- a sealed value never changes under the same key version.
  IF OLD.canonical_sealed IS NULL AND NEW.canonical_sealed IS NOT NULL
      AND OLD.canonical_bytes IS NOT NULL AND NEW.canonical_bytes IS NULL
      AND (to_jsonb(NEW) - 'canonical_bytes' - 'canonical_sealed') = (to_jsonb(OLD) - 'canonical_bytes' - 'canonical_sealed') THEN
    RETURN NEW;
  END IF;
  IF OLD.canonical_sealed IS NOT NULL AND NEW.canonical_sealed IS NOT NULL
      AND OLD.canonical_bytes IS NULL AND NEW.canonical_bytes IS NULL
      AND substring(NEW.canonical_sealed from 2 for 8) <> substring(OLD.canonical_sealed from 2 for 8)
      AND (to_jsonb(NEW) - 'canonical_sealed') = (to_jsonb(OLD) - 'canonical_sealed') THEN
    RETURN NEW;
  END IF;

  -- Existing Task 2 rows are deliberately not reinterpreted. New continuous
  -- sync rows are fenced by this transition graph and repository CAS.
  IF OLD.logical_mailbox IS NULL THEN
    IF NEW.logical_mailbox IS NOT NULL OR NEW.authority_epoch IS NOT NULL
        OR NEW.operation_kind IS NOT NULL OR (NEW.canonical_bytes IS NOT NULL OR NEW.canonical_sealed IS NOT NULL)
        OR NEW.provider_started_at IS NOT NULL OR NEW.reconciliation_started_at IS NOT NULL
        OR NEW.evidence_kind IS NOT NULL OR NEW.message_id IS NOT NULL OR NEW.provider_mailbox_id IS NOT NULL OR NEW.raw_id IS NOT NULL
        OR NEW.provider_reference IS NOT NULL OR NEW.sent_copy_state IS NOT NULL THEN
      RAISE EXCEPTION 'legacy operation cannot become continuous sync operation' USING ERRCODE='23514';
    END IF;
    IF NEW.state = OLD.state THEN
      RETURN NEW;
    END IF;
    IF OLD.state = 'pending' AND NOT NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
      RETURN NEW;
    END IF;
    IF OLD.state = 'delivery_uncertain' AND NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted') THEN
      RETURN NEW;
    END IF;
    RAISE EXCEPTION 'invalid legacy operation state transition' USING ERRCODE='23514';
  END IF;
  IF NEW.logical_mailbox IS DISTINCT FROM OLD.logical_mailbox
      OR NEW.authority_epoch IS DISTINCT FROM OLD.authority_epoch
      OR NEW.operation_kind IS DISTINCT FROM OLD.operation_kind
      OR NEW.canonical_bytes IS DISTINCT FROM OLD.canonical_bytes
      OR NEW.canonical_sealed IS DISTINCT FROM OLD.canonical_sealed
      OR NEW.evidence_kind IS DISTINCT FROM OLD.evidence_kind
      OR NEW.message_id IS DISTINCT FROM OLD.message_id
      OR NEW.provider_mailbox_id IS DISTINCT FROM OLD.provider_mailbox_id
      OR NEW.raw_id IS DISTINCT FROM OLD.raw_id
      OR NEW.digest IS DISTINCT FROM OLD.digest THEN
    RAISE EXCEPTION 'immutable continuous sync operation identity' USING ERRCODE='23514';
  END IF;
  -- A proven RetrySafe error is the sole transition that may discard a prior
  -- attempt's ambiguity boundary. The new attempt must record its own start
  -- before provider I/O; every other start-evidence rewrite is forbidden.
  IF OLD.provider_started_at IS NOT NULL AND NEW.provider_started_at IS DISTINCT FROM OLD.provider_started_at
      AND NOT (
        (OLD.state = 'executing' OR (OLD.state = 'reconciling' AND OLD.operation_kind IN ('move','delete')))
        AND NEW.state = 'pending'
        AND NEW.retry_disposition = 'safe'
        AND NEW.provider_started_at IS NULL
      ) THEN
    RAISE EXCEPTION 'provider start evidence is immutable' USING ERRCODE='23514';
  END IF;
  IF OLD.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
    IF OLD.state = 'delivery_uncertain' AND NEW.reconciled
        AND NEW.state IN ('applied','rejected','conflicted') THEN
      RETURN NEW;
    END IF;
    RAISE EXCEPTION 'continuous sync terminal operation is immutable' USING ERRCODE='23514';
  END IF;
  IF NEW.state = OLD.state THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'pending' AND NEW.state = 'executing' THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'executing' AND NEW.state = 'pending'
      AND NEW.retry_disposition = 'safe'
      AND NOT NEW.reconciled
      AND octet_length(NEW.result) = 0
      AND NEW.lease_owner IS NULL
      AND NEW.lease_expires_at IS NULL THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'executing' AND NEW.state IN ('reconciling','applied','rejected','conflicted','delivery_uncertain') THEN
    RETURN NEW;
  END IF;
  IF OLD.state = 'reconciling' AND NEW.state IN ('applied','rejected','conflicted','delivery_uncertain') THEN
    RETURN NEW;
  END IF;
  -- A move or a delete whose outcome was unknown and that the projection then
  -- proved did not happen (the message is still in its source; for a move,
  -- also not in the destination) is tried again: the same shape as a safe
  -- retry.
  IF OLD.state = 'reconciling' AND NEW.state = 'pending'
      AND OLD.operation_kind IN ('move','delete')
      AND NEW.retry_disposition = 'safe'
      AND NOT NEW.reconciled
      AND octet_length(NEW.result) = 0
      AND NEW.provider_started_at IS NULL
      AND NEW.lease_owner IS NULL
      AND NEW.lease_expires_at IS NULL THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'invalid continuous sync operation state transition' USING ERRCODE='23514';
END
$$;
