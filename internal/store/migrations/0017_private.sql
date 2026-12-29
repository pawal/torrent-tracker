-- A private tracker answers every probe but refuses anyone without an account,
-- so it is tracked like any other and kept off the client lists.
ALTER TABLE trackers ADD COLUMN private INTEGER NOT NULL DEFAULT 0;
