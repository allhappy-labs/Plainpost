-- Retain only redacted terminal results and non-secret deduplication metadata
-- after disconnect. Account/connection removal still cascades this history.
ALTER TABLE node_calendar_setup ADD COLUMN terminal_result BYTEA;
ALTER TABLE node_calendar_setup ADD CONSTRAINT node_calendar_setup_result_bound
 CHECK(terminal_result IS NULL OR octet_length(terminal_result) <= 1048576);
