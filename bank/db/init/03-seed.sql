-- 03-seed.sql: starting data for local development (same as cmd/api).

INSERT INTO accounts (id, kind, owner, balance_cents, overdraft_cents, frozen) VALUES
    ('acc-01', 'savings', 'Alice', 100000,     0, false),
    ('acc-02', 'current', 'Bob',    20000, 10000, false),
    ('acc-03', 'savings', 'Carol',   5000,     0, true);   -- frozen: deposits refused
