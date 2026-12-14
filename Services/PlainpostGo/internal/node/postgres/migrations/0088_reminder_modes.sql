-- plainpost:expand
-- A snooze's mode says what a reply does: standard and if_no_reply wake on one, regardless never
-- does. wake_reason tells a reply's wake apart from a return a block rule only silenced (both
-- set early_wake), which came back at its time. Node snoozes keep their tenant column and
-- row-level security; a snooze already waiting is standard.
ALTER TABLE node_snoozes
    ADD COLUMN mode TEXT NOT NULL DEFAULT 'standard' CHECK (mode IN ('standard','if_no_reply','regardless')),
    ADD COLUMN wake_reason TEXT CHECK (wake_reason IN ('reply'));
