-- The quiz store's schema, first step. Questions live in their own table keyed by a
-- content fingerprint so a thousand quizzes over one questions file store the set
-- once; a questions-file edit cannot disturb a quiz already in progress, and drift is
-- noticed by comparing hashes.

CREATE TABLE IF NOT EXISTS question_sets (
    hash       text PRIMARY KEY,
    body       jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- One row per quiz. `version` is the optimistic-lock token Save's CAS updates;
-- `phase` duplicates status's phase into a column so allowance queries never parse
-- JSONB; `address`/`created_at` serve the per-address allowance and its tie-break.
-- The IPv6 /48 columns and every secondary index arrive with the PR that first
-- queries them — unused indexes cost writes from day one.

CREATE TABLE IF NOT EXISTS quizzes (
    id                 text PRIMARY KEY,
    address            text NOT NULL DEFAULT '',
    created_at         timestamptz NOT NULL,
    expires_at         timestamptz NOT NULL,
    version            bigint NOT NULL DEFAULT 1,
    spec               jsonb NOT NULL,
    status             jsonb NOT NULL,
    phase              text NOT NULL,
    question_set_hash  text NOT NULL REFERENCES question_sets (hash)
);