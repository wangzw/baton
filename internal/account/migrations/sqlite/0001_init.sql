CREATE TABLE accounts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    dir TEXT NOT NULL UNIQUE,
    token TEXT NOT NULL,
    token_index TEXT NOT NULL UNIQUE,
    token_set_at INTEGER NOT NULL,
    token_expires_at INTEGER,
    status TEXT NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    failures INTEGER NOT NULL DEFAULT 0,
    attempted_at INTEGER NOT NULL,
    fetched_at INTEGER NOT NULL,
    five_hour_used REAL,
    five_hour_resets_at INTEGER,
    seven_day_used REAL,
    seven_day_resets_at INTEGER
);
