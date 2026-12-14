-- plainpost:expand
-- A bulk mail job's moves (source 'bulk_mail') have their own worker, and the
-- unread counts leave out a message whose bulk move is still queued. Get Me To
-- Zero queues tens of thousands of moves at once. Each claim class has its own
-- partial work index, so neither worker scans past the other's backlog (the
-- tenant erase's unfiltered drain keeps node_ingest_actions_work), and the
-- unread count finds a message's queued bulk move by index. Like every tenant
-- table's index, each leads with tenant_id (row-level security filters on it).
CREATE INDEX node_ingest_actions_work_bulk ON node_ingest_actions(tenant_id, next_attempt_at, created_at) WHERE state IN ('pending','running') AND source='bulk_mail';
CREATE INDEX node_ingest_actions_work_foreground ON node_ingest_actions(tenant_id, next_attempt_at, created_at) WHERE state IN ('pending','running') AND source<>'bulk_mail';
CREATE INDEX node_ingest_actions_bulk_pending ON node_ingest_actions(tenant_id, account_id, message_id) WHERE state IN ('pending','running') AND source='bulk_mail';
