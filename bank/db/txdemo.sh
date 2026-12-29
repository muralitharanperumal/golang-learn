#!/usr/bin/env bash
# Postgres transactions by hand: two psql sessions (A and B) run at the
# same time against a demo account tx-dave (25.00), like two API pods.
#
#   ./db/txdemo.sh basics        BEGIN / ROLLBACK in one session
#   ./db/txdemo.sh visibility    what B sees while A's change is uncommitted
#   ./db/txdemo.sh lost-update   read, check, write in the app: 40.00 paid out of 25.00
#   ./db/txdemo.sh for-update    the same, with SELECT ... FOR UPDATE: B waits
#   ./db/txdemo.sh atomic        the same with one UPDATE ... WHERE balance >= amount
#   ./db/txdemo.sh aborted       after an error, the transaction refuses everything
#   ./db/txdemo.sh deadlock      A locks dave then erin, B locks erin then dave
#   ./db/txdemo.sh lock-timeout  B gives up waiting for A's lock after 500ms
#
# Needs bank-db running (docker compose up -d). The tx- accounts are
# deleted at the end.
set -u

# One psql session as bank_app (the app's own user), SQL from stdin.
# -h localhost: a TCP connection with a password check, like the app.
# -tAq: tuples only, unaligned, quiet (no headers, no "UPDATE 1" lines).
# The first line given to every session defines :log, which prints the
# time (minutes:seconds.milliseconds) and a message. :log 'hi' becomes
#   SELECT to_char(clock_timestamp(), 'MI:SS.MS') || ' ' || 'hi'
PRE=$(cat <<'EOF'
\set log 'SELECT to_char(clock_timestamp(), ''MI:SS.MS'') || '' '' || '
EOF
)
# $1 (optional) names the session. Error lines from psql have no time, so
# awk gives each one the time of the session's last :log line (and the
# session's name): then sorting keeps them in the right place.
sess() {
	{ echo "$PRE"; cat; } |
		docker exec -i -e PGPASSWORD=bank_app bank-db \
			psql -h localhost -U bank_app -d bank -tAq 2>&1 |
		awk -v who="${1:+$1: }" '
			$1 ~ /^[0-9][0-9]:[0-9][0-9]\.[0-9]+$/ { t = $1; print; next }
			{ print (t == "" ? "00:00.000" : t) "   " who $0 }'
}
admin() { docker exec -i bank-db psql -U bank -d bank -tAq "$@"; }

reset() {
	admin -c "INSERT INTO accounts (id, kind, owner, balance_cents)
	          VALUES ('tx-dave', 'savings', 'Dave', 2500)
	          ON CONFLICT (id) DO UPDATE SET balance_cents = 2500;"
	echo "tx-dave starts with 2500 (25.00)"
}
reset2() { # tx-dave AND tx-erin, for the two-account demos
	reset
	admin -c "INSERT INTO accounts (id, kind, owner, balance_cents)
	          VALUES ('tx-erin', 'savings', 'Erin', 2500)
	          ON CONFLICT (id) DO UPDATE SET balance_cents = 2500;"
	echo "tx-erin starts with 2500 (25.00)"
}
final2() { echo "final balances in the DB: $(admin -c "SELECT string_agg(id || '=' || balance_cents, '  ' ORDER BY id) FROM accounts WHERE id IN ('tx-dave', 'tx-erin')")"; }
final() { echo "final balance in the DB: $(admin -c "SELECT balance_cents FROM accounts WHERE id = 'tx-dave'")"; }
cleanup() { admin -c "DELETE FROM accounts WHERE id IN ('tx-dave', 'tx-erin');"; }
trap cleanup EXIT

# Run session A and B in parallel, then print both, sorted by time.
two() {
	local dir
	dir=$(mktemp -d)
	sess A <"$1" >"$dir/a" &
	sess B <"$2" >"$dir/b" &
	wait
	sort -s -k1,1 "$dir/a" "$dir/b"
	rm -r "$dir"
}

# Write a session's SQL to a temp file (from a heredoc).
sqlfile() { local f; f=$(mktemp); cat >"$f"; echo "$f"; }

case "${1:-}" in
basics)
	reset
	sess <<'SQL'
:log 'BEGIN';
BEGIN;
UPDATE accounts SET balance_cents = balance_cents - 2000 WHERE id = 'tx-dave';
:log 'inside the transaction, after UPDATE: ' || (SELECT balance_cents FROM accounts WHERE id = 'tx-dave');
ROLLBACK;
:log 'after ROLLBACK: ' || (SELECT balance_cents FROM accounts WHERE id = 'tx-dave');
SQL
	final
	;;

visibility)
	reset
	A=$(sqlfile <<'SQL'
BEGIN;
UPDATE accounts SET balance_cents = balance_cents - 2000 WHERE id = 'tx-dave';
:log 'A: UPDATE done (500), NOT committed yet';
SELECT pg_sleep(2) \g /dev/null
COMMIT;
:log 'A: COMMIT';
SQL
)
	B=$(sqlfile <<'SQL'
SELECT pg_sleep(1) \g /dev/null
:log 'B: reads ' || (SELECT balance_cents FROM accounts WHERE id = 'tx-dave') || '   (A has not committed)';
:log 'B: tries an UPDATE of the same row...';
UPDATE accounts SET balance_cents = balance_cents WHERE id = 'tx-dave';
:log 'B: ...UPDATE finished (it had to wait for A)';
:log 'B: reads ' || (SELECT balance_cents FROM accounts WHERE id = 'tx-dave');
SQL
)
	two "$A" "$B"
	final
	;;

lost-update | for-update)
	reset
	LOCK=""
	[ "$1" = for-update ] && LOCK="FOR UPDATE"
	# Both sessions do what our Go code would do: read the balance into
	# the app (\gset stores it in :bal), check it, write the new value.
	session() { # $1 = name, $2 = start delay, $3 = think time
		cat <<SQL
SELECT pg_sleep($2) \g /dev/null
BEGIN;
:log '$1: SELECT balance $LOCK ...';
SELECT balance_cents AS bal FROM accounts WHERE id = 'tx-dave' $LOCK \gset
:log '$1: ...got ' || :bal;
SELECT pg_sleep($3) \g /dev/null
SELECT :bal >= 2000 AS ok \gset
\if :ok
  UPDATE accounts SET balance_cents = :bal - 2000 WHERE id = 'tx-dave';
  :log '$1: check ' || :bal || ' >= 2000 OK, wrote ' || (:bal - 2000);
  COMMIT;
  :log '$1: COMMIT (paid out 20.00)';
\else
  :log '$1: check ' || :bal || ' >= 2000 FAILED: insufficient funds';
  ROLLBACK;
  :log '$1: ROLLBACK';
\endif
SQL
	}
	A=$(session A 0 1 | sqlfile)
	B=$(session B 0.3 1.5 | sqlfile)
	if [ "$1" = for-update ]; then
		# A third session looks at B while it waits.
		C=$(sqlfile <<'SQL'
SELECT pg_sleep(0.6) \g /dev/null
:log 'C: pg_stat_activity says: ' || string_agg(
	'pid ' || pid || ' ' || coalesce(wait_event_type || '/' || wait_event, 'running') ||
	' blocked by ' || coalesce(nullif(pg_blocking_pids(pid)::text, '{}'), 'nobody'), ' | ')
	FROM pg_stat_activity
	WHERE usename = 'bank_app' AND state <> 'idle' AND pid <> pg_backend_pid();
SQL
)
		dir=$(mktemp -d)
		sess A <"$A" >"$dir/a" & sess B <"$B" >"$dir/b" & sess C <"$C" >"$dir/c" &
		wait
		sort -s -k1,1 "$dir"/*
		rm -r "$dir"
	else
		two "$A" "$B"
	fi
	final
	;;

atomic)
	reset
	# No read into the app at all: the check is IN the UPDATE (WHERE ...).
	A=$(sqlfile <<'SQL'
BEGIN;
WITH u AS (UPDATE accounts SET balance_cents = balance_cents - 2000
           WHERE id = 'tx-dave' AND balance_cents >= 2000 RETURNING balance_cents)
:log 'A: UPDATE ... WHERE balance >= 2000: rows changed = ' || count(*) FROM u;
SELECT pg_sleep(1) \g /dev/null
COMMIT;
:log 'A: COMMIT';
SQL
)
	B=$(sqlfile <<'SQL'
SELECT pg_sleep(0.3) \g /dev/null
:log 'B: the same UPDATE...';
WITH u AS (UPDATE accounts SET balance_cents = balance_cents - 2000
           WHERE id = 'tx-dave' AND balance_cents >= 2000 RETURNING balance_cents)
:log 'B: ...rows changed = ' || count(*) || '   (0 = refused: not enough money)' FROM u;
SQL
)
	two "$A" "$B"
	final
	;;

aborted)
	reset
	sess <<'SQL'
BEGIN;
:log 'UPDATE that breaks a CHECK (savings to -975.00):';
UPDATE accounts SET balance_cents = -97500 WHERE id = 'tx-dave';
:log 'a harmless SELECT after the error:';
SELECT 1;
ROLLBACK;
:log 'after ROLLBACK, the same SELECT works again: ' || (SELECT 1);
SQL
	final
	;;

deadlock)
	reset2
	# Each session is a transfer of 1.00, but they lock in OPPOSITE order:
	# A: dave -> erin locks dave first; B: erin -> dave locks erin first.
	A=$(sqlfile <<'SQL'
BEGIN;
UPDATE accounts SET balance_cents = balance_cents - 100 WHERE id = 'tx-dave';
:log 'A: locked dave (withdrew 1.00)';
SELECT pg_sleep(0.5) \g /dev/null
:log 'A: now wants erin...';
UPDATE accounts SET balance_cents = balance_cents + 100 WHERE id = 'tx-erin';
:log 'A: ...got erin, deposited 1.00';
COMMIT;
:log 'A: COMMIT';
SQL
)
	B=$(sqlfile <<'SQL'
BEGIN;
UPDATE accounts SET balance_cents = balance_cents - 100 WHERE id = 'tx-erin';
:log 'B: locked erin (withdrew 1.00)';
SELECT pg_sleep(0.5) \g /dev/null
:log 'B: now wants dave...';
UPDATE accounts SET balance_cents = balance_cents + 100 WHERE id = 'tx-dave';
:log 'B: ...got dave, deposited 1.00';
COMMIT;
:log 'B: COMMIT';
SQL
)
	two "$A" "$B"
	final2
	;;

lock-timeout)
	reset
	A=$(sqlfile <<'SQL'
BEGIN;
SELECT 1 FROM accounts WHERE id = 'tx-dave' FOR UPDATE \g /dev/null
:log 'A: locked dave, now busy for 2s';
SELECT pg_sleep(2) \g /dev/null
COMMIT;
:log 'A: COMMIT';
SQL
)
	B=$(sqlfile <<'SQL'
SELECT pg_sleep(0.2) \g /dev/null
BEGIN;
SET LOCAL lock_timeout = '500ms';
:log 'B: SET LOCAL lock_timeout = 500ms, then SELECT dave FOR UPDATE...';
SELECT 1 FROM accounts WHERE id = 'tx-dave' FOR UPDATE \g /dev/null
:log 'B: ...got the lock';
ROLLBACK;
:log 'B: ROLLBACK, done';
SQL
)
	two "$A" "$B"
	final
	;;

*)
	sed -n '2,16p' "$0"
	exit 1
	;;
esac
