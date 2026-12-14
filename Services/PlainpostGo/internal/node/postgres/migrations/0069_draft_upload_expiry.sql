-- A draft upload's expiry moves when it is completed and each time it is read (the read
-- route, or a save naming it): a resumed upload must outlive the save that uses it, or the
-- save would settle as a terminal conflict. 0068 fixed expires_at at created_at + 24 hours;
-- it is now at least that.
ALTER TABLE node_draft_uploads
  DROP CONSTRAINT node_draft_uploads_lifetime,
  ADD CONSTRAINT node_draft_uploads_lifetime CHECK (expires_at >= created_at + interval '24 hours');
