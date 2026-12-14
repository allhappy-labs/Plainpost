
CREATE TABLE IF NOT EXISTS calendar_failed_file_erasures (
 kept TEXT NOT NULL CHECK(length(CAST(kept AS BLOB)) BETWEEN 1 AND 512),
 erased_account TEXT NOT NULL CHECK(length(CAST(erased_account AS BLOB)) BETWEEN 1 AND 512),
 device_account TEXT NOT NULL CHECK(length(CAST(device_account AS BLOB)) <= 512),
 PRIMARY KEY(kept,erased_account)
) WITHOUT ROWID;
