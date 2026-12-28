-- Times are in milliseconds since 1970.

CREATE TABLE changes (
    id        INTEGER PRIMARY KEY,
    url       TEXT NOT NULL UNIQUE,
    forge     TEXT NOT NULL,
    repo      TEXT NOT NULL,
    number    INTEGER NOT NULL,
    title     TEXT NOT NULL,
    state     TEXT NOT NULL
) STRICT;

CREATE TABLE reviews (
    id         INTEGER PRIMARY KEY,
    change_id  INTEGER REFERENCES changes (id), -- null without a pull request
    dry_run    INTEGER NOT NULL,
    head       TEXT NOT NULL,                   -- empty while it is not known
    merge_base TEXT NOT NULL DEFAULT '',
    round      INTEGER NOT NULL DEFAULT 0,
    started    INTEGER NOT NULL,
    finished   INTEGER,                         -- null while it runs, and after a crash
    outcome    TEXT NOT NULL,
    result     TEXT NOT NULL DEFAULT '',
    error      TEXT NOT NULL DEFAULT '',
    review_url TEXT NOT NULL DEFAULT '',        -- empty unless it was posted
    report     TEXT NOT NULL DEFAULT '',        -- JSON, or empty when it failed without one
    lock       TEXT NOT NULL,                   -- the name of the file that is locked while it runs
    config     TEXT NOT NULL DEFAULT '',        -- the name of the profile, or empty when it is not known
    lgta_version TEXT NOT NULL DEFAULT '',      -- of the lgta that ran it, or empty when it is not known
    -- How many lines the change adds and removes, and how many the patches that the reviewers got do. In a review of what
    -- is new, these patches start from the last review, except for files where it is not clear what is new. So the reviewed
    -- lines are not a part of the others, and can be more. Files that lgta leaves out, such as lock files and generated
    -- ones, do not count. All four are null when the review failed before it knew what to review, or an earlier lgta ran
    -- it.
    lines_added            INTEGER,
    lines_removed          INTEGER,
    reviewed_lines_added   INTEGER,
    reviewed_lines_removed INTEGER
) STRICT;

CREATE INDEX reviews_by_change ON reviews (change_id, id);
CREATE INDEX running_reviews ON reviews (outcome) WHERE outcome = 'running';

-- What an agent did for a review, once for each part of the change that it had.
CREATE TABLE runs (
    id                 INTEGER PRIMARY KEY,
    review_id          INTEGER NOT NULL REFERENCES reviews (id),
    role               TEXT NOT NULL,
    reviewer           TEXT NOT NULL,
    agent              TEXT NOT NULL,
    model              TEXT NOT NULL,
    auth               TEXT NOT NULL,
    input_tokens       INTEGER NOT NULL,
    cache_read_tokens  INTEGER NOT NULL,
    cache_write_tokens INTEGER NOT NULL,
    output_tokens      INTEGER NOT NULL,
    cost_usd           REAL, -- null when the agent reported no price
    seconds            REAL NOT NULL,
    finished           INTEGER NOT NULL,
    -- These two are what the profile said, and null when an earlier lgta saved the run.
    effort             TEXT, -- empty when the agent chose
    focus              TEXT, -- empty for everything; a judge ignores it
    -- The exact name of the model that answered, as the agent reported it. It is empty when it reported none. With some
    -- providers, pi does not look at the name in the answer and reports the one that it asked for.
    reported_model     TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX runs_by_review ON runs (review_id);
CREATE INDEX runs_by_time ON runs (finished);

-- The commit statuses that say that this machine reviews a change. One is here until the review has written how it ended,
-- so that the next one can tell it from the status of another machine.
CREATE TABLE claims (
    change_url TEXT PRIMARY KEY,
    head       TEXT NOT NULL,
    status_id  INTEGER NOT NULL, -- 0 while it is not known
    made       INTEGER NOT NULL
) STRICT;
