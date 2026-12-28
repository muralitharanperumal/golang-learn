-- 02-roles.sql: a limited login for the Go API (least privilege).
-- The superuser `bank` (from POSTGRES_USER) is for setup only.

-- LOGIN = may connect. The password is for local development only.
CREATE ROLE bank_app LOGIN PASSWORD 'bank_app';

-- Read and change rows; NOT delete them, NOT drop or alter tables.
-- Money records should never be deleted by the app.
GRANT SELECT, INSERT, UPDATE ON accounts TO bank_app;
