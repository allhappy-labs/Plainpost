
CREATE TABLE IF NOT EXISTS calendar_retired_secrets (
 device_account TEXT NOT NULL CHECK(length(CAST(device_account AS BLOB)) BETWEEN 1 AND 512),
 connection_id TEXT NOT NULL CHECK(length(CAST(connection_id AS BLOB)) BETWEEN 1 AND 512),
 PRIMARY KEY(device_account,connection_id)
) WITHOUT ROWID;
