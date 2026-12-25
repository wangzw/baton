CREATE TABLE readings (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id INTEGER NOT NULL,
    taken_at INTEGER NOT NULL,
    in_use INTEGER NOT NULL DEFAULT 0,
    five_hour_used REAL,
    five_hour_resets_at INTEGER,
    seven_day_used REAL,
    seven_day_resets_at INTEGER
);

CREATE INDEX readings_taken_at ON readings (taken_at);
