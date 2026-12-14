-- The weighted search index (core/policy/searchrank). A message's search
-- document keeps its text in four weight classes (subject A, sender B,
-- recipients and attachment names C, body D), with HTML bodies as text and
-- Latin diacritics folded, so the Node ranks a subject or sender match over a
-- body mention as the device does. search_scope 3 (headers only) and 4 (full)
-- mark the new documents; 1 and 2 are the flat ones every row holds now.
--
-- Nothing is rewritten here. The applied markers are forgotten, so the
-- Rebuilder's reconcile at start reads each mail account's rows once, finds
-- them on a legacy scope and queues its rebuild; the rebuild rewrites them in
-- batches in the background while search goes on (a flat row ranks as all
-- body until it is rewritten). Queued rebuilds keep going, to the new scopes.
--
-- Not expand: an older binary would take a queued rebuild to 3 or 4 for a full
-- one and label its flat documents with the new scope.
--
-- The widened check on node_messages stays NOT VALID: every row holds 1 or 2,
-- which it allows, and validating would scan the whole table while this
-- transaction holds its ACCESS EXCLUSIVE lock. New writes are checked.
ALTER TABLE node_messages DROP CONSTRAINT node_messages_search_scope;
ALTER TABLE node_messages ADD CONSTRAINT node_messages_search_scope CHECK (search_scope IN (1, 2, 3, 4)) NOT VALID;
ALTER TABLE node_messages ALTER COLUMN search_scope SET DEFAULT 4;

ALTER TABLE node_search_rebuilds DROP CONSTRAINT node_search_rebuilds_target_check;
UPDATE node_search_rebuilds SET target = target + 2, after_message = '';
ALTER TABLE node_search_rebuilds ADD CONSTRAINT node_search_rebuilds_target_check CHECK (target IN (3, 4));

DELETE FROM node_search_applied;
ALTER TABLE node_search_applied DROP CONSTRAINT node_search_applied_scope_check;
ALTER TABLE node_search_applied ADD CONSTRAINT node_search_applied_scope_check CHECK (scope IN (3, 4));
