-- Applied at startup under an advisory lock. Every statement is idempotent.

-- One row per account that has ever been struck. It is the lock that serialises
-- changes to an account's strikes, and `version` orders its permission states.
CREATE TABLE IF NOT EXISTS accounts (
    user_id text   PRIMARY KEY,
    version bigint NOT NULL DEFAULT 0
);

-- One row per event that either policy flagged. The primary key is what makes
-- redelivered events harmless.
CREATE TABLE IF NOT EXISTS decisions (
    event_id       text        PRIMARY KEY,
    room_id        text        NOT NULL,
    user_id        text        NOT NULL,
    live_version   text        NOT NULL,
    live_action    text        NOT NULL,
    live_rule      text        NOT NULL,
    shadow_version text        NOT NULL,
    shadow_action  text        NOT NULL,
    shadow_rule    text        NOT NULL,
    signals        jsonb       NOT NULL,
    received_at    timestamptz NOT NULL,
    decided_at     timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS decisions_decided_at ON decisions (decided_at);

CREATE TABLE IF NOT EXISTS cases (
    id               bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id          text        NOT NULL,
    room_id          text        NOT NULL,
    category         text        NOT NULL,
    rule_id          text        NOT NULL,
    points           int         NOT NULL,
    hits             int         NOT NULL DEFAULT 1,
    evidence         jsonb       NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
    due_at           timestamptz NOT NULL,
    status           text        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'claimed', 'resolved')),
    claimed_by       text,
    lease_token      uuid,
    lease_expires_at timestamptz,
    verdict          text        CHECK (verdict IN ('violation', 'clear')),
    resolved_at      timestamptz
);
-- Repeat signals join the open case instead of flooding the queue. Once it is
-- claimed they start a new one, so nothing is resolved without being seen.
DROP INDEX IF EXISTS cases_unresolved; -- the older rule: joined claimed cases too
CREATE UNIQUE INDEX IF NOT EXISTS cases_open ON cases (user_id, room_id, category) WHERE status = 'open';
CREATE INDEX IF NOT EXISTS cases_queue ON cases (due_at) WHERE status <> 'resolved';

-- A strike and the penalty it caused. Exactly one of event_id / case_id is set.
CREATE TABLE IF NOT EXISTS strikes (
    id              bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id         text        NOT NULL REFERENCES accounts,
    category        text        NOT NULL,
    rule_id         text        NOT NULL,
    points          int         NOT NULL,
    event_id        text        UNIQUE REFERENCES decisions,
    case_id         bigint      UNIQUE REFERENCES cases,
    issued_by       text        NOT NULL,
    created_at      timestamptz NOT NULL,
    expires_at      timestamptz NOT NULL,
    revoked_at      timestamptz,
    penalty_level   int         NOT NULL,
    penalty_name    text        NOT NULL,
    penalty_blocks  text[]      NOT NULL,
    penalty_ends_at timestamptz,
    CHECK ((event_id IS NULL) <> (case_id IS NULL))
);
CREATE INDEX IF NOT EXISTS strikes_user ON strikes (user_id, created_at, id);

CREATE TABLE IF NOT EXISTS appeals (
    id         bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    strike_id  bigint      NOT NULL UNIQUE REFERENCES strikes,
    reason     text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    verdict    text        CHECK (verdict IN ('upheld', 'overturned')),
    decided_by text,
    decided_at timestamptz
);
CREATE INDEX IF NOT EXISTS appeals_open ON appeals (created_at) WHERE verdict IS NULL;

-- Transactional outbox: messages commit with the change they describe, and the
-- relay publishes them afterwards.
CREATE TABLE IF NOT EXISTS outbox (
    id         bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind       text        NOT NULL,
    user_id    text        NOT NULL,
    payload    jsonb       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS audit_log (
    id     bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at     timestamptz NOT NULL DEFAULT clock_timestamp(),
    actor  text        NOT NULL,
    action text        NOT NULL,
    target text        NOT NULL,
    detail jsonb       NOT NULL
);
