-- 01-schema.sql: the bank's tables.
-- Runs automatically ONCE, when the Postgres data volume is first created.

CREATE TABLE accounts (
    -- Same rule as the API's validID regexp: the DB enforces it too.
    id              TEXT        PRIMARY KEY
                                CHECK (id ~ '^[A-Za-z0-9_-]{1,64}$'),
    kind            TEXT        NOT NULL
                                CHECK (kind IN ('savings', 'current')),
    owner           TEXT        NOT NULL
                                CHECK (btrim(owner) <> ''),
    -- Money as integer cents (matches Go's int64), never FLOAT.
    balance_cents   BIGINT      NOT NULL,
    overdraft_cents BIGINT      NOT NULL DEFAULT 0
                                CHECK (overdraft_cents >= 0),
    frozen          BOOLEAN     NOT NULL DEFAULT false,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    -- Rules that involve more than one column get a name, so the error
    -- message says WHICH rule was broken.
    CONSTRAINT balance_within_overdraft
        CHECK (balance_cents >= -overdraft_cents),
    CONSTRAINT savings_no_overdraft
        CHECK (kind = 'current' OR overdraft_cents = 0)
);
