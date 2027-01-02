-- The quiz store's schema, first step. Questions live in their own table keyed
-- by a content fingerprint so that a thousand quizzes started from the same
-- questions file store the set once: `hash` is the SHA-256 of the canonical
-- question text computed when a quiz is created, and every quiz references the
-- one row it played against. A questions-file edit therefore cannot disturb a
-- quiz already in progress; drift between the running file and stored sets is
-- noticed by comparing hashes, not by deciding which questions are playable.

CREATE TABLE IF NOT EXISTS question_sets (
    hash       text PRIMARY KEY,
    body       jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- One row per quiz. `version` is the optimistic-lock token: Save writes with
-- WHERE version = <the one Get read>, so two servers saving the same quiz leave
-- exactly one winner and the loser answers "stale write". `phase` duplicates the
-- phase from status into a column so allowance queries ("drop finished quizzes",
-- count unfinished ones) never parse JSONB; it is written on every Save anyway.
-- `address` remembers who opened the quiz for the per-address allowance, and
-- `created_at` breaks ties when dropping an address's oldest finished quiz. The
-- IPv6 /48 columns and every secondary index arrive with the PR that first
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