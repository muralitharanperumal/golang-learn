// Package pgstore keeps bank accounts in Postgres.
//
// The business rules (limits, overdraft, frozen) stay in package bank:
// rows are turned into the same Go account types, so the rules are written
// once. The table's CHECK constraints are a safety net underneath.
package pgstore

import (
	"bank"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	// Registers the "pgx" driver with database/sql (see cmd/dbcheck).
	_ "github.com/jackc/pgx/v5/stdlib"
)

// Store reads and writes accounts in Postgres. Safe for use by many
// goroutines, because *sql.DB is.
type Store struct {
	db    *sql.DB
	fraud bank.FraudChecker // may be nil: no fraud check
}

// New wraps a pool the caller owns: the caller opens it and closes it.
// fraud may be nil, which means transfers are not fraud-checked.
func New(db *sql.DB, fraud bank.FraudChecker) *Store {
	return &Store{db: db, fraud: fraud}
}

// Connect opens a pool with sensible limits and checks it with a ping.
func Connect(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		db.Close() // don't leak the pool when we return an error
		return nil, fmt.Errorf("connect: %w", err)
	}
	return db, nil
}

// The values of the kind column. Only this file knows them.
const (
	kindSavings = "savings"
	kindCurrent = "current"
)

// row is one accounts row, as plain Go values.
type row struct {
	kind      string
	owner     string
	balance   int64
	overdraft int64
	frozen    bool
}

// toRow turns a Go account into a row: the Go TYPE picks the kind.
// It reads the fields without the lock, so acc must not be shared with
// other goroutines yet (true for a new account being opened).
func toRow(acc bank.BankAccount) (row, error) {
	switch a := acc.(type) {
	case *bank.SavingsAccount:
		if a == nil { // a typed nil: the interface isn't nil, the pointer is
			break
		}
		return row{kind: kindSavings, owner: a.Owner, balance: a.Balance, frozen: a.Frozen}, nil
	case *bank.CurrentAccount:
		if a == nil {
			break
		}
		return row{kind: kindCurrent, owner: a.Owner, balance: a.Balance, overdraft: a.Overdraft, frozen: a.Frozen}, nil
	}
	// A nil interface, a nil pointer, or a type the table can't store.
	return row{}, fmt.Errorf("account type %T: %w", acc, bank.ErrInvalidData)
}

// fromRow turns a row into a Go account: the KIND picks the Go type.
func fromRow(r row) (bank.BankAccount, error) {
	// The BaseAccount is built INSIDE each literal: a shared `base`
	// variable would be copied in, mutex and all (go vet: copylocks).
	switch r.kind {
	case kindSavings:
		return &bank.SavingsAccount{
			BaseAccount: bank.BaseAccount{Owner: r.owner, Balance: r.balance, Frozen: r.frozen},
		}, nil
	case kindCurrent:
		return &bank.CurrentAccount{
			BaseAccount: bank.BaseAccount{Owner: r.owner, Balance: r.balance, Frozen: r.frozen},
			Overdraft:   r.overdraft,
		}, nil
	}
	return nil, fmt.Errorf("unknown kind %q: %w", r.kind, bank.ErrInvalidData)
}

// Open saves a new account under id.
func (s *Store) Open(ctx context.Context, id string, acc bank.BankAccount) error {
	r, err := toRow(acc)
	if err != nil {
		return fmt.Errorf("open %s: %w", id, err)
	}

	// ExecContext: for SQL that returns no rows (INSERT, UPDATE, DELETE).
	// created_at is left out: the table's DEFAULT now() fills it in.
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO accounts (id, kind, owner, balance_cents, overdraft_cents, frozen)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		id, r.kind, r.owner, r.balance, r.overdraft, r.frozen)
	if err != nil {
		return fmt.Errorf("open %s: %w", id, mapErr(err))
	}
	return nil
}

// Get loads one account. The result is a fresh Go value, a COPY of the
// row: changing it does not change the database.
func (s *Store) Get(ctx context.Context, id string) (bank.BankAccount, error) {
	acc, err := loadAccount(ctx, s.db, id, "")
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", id, err)
	}
	return acc, nil
}

// querier is what loadAccount needs: both *sql.DB (no transaction) and
// *sql.Tx (inside one) have this method, so loadAccount works with
// either. Another small interface, defined where it's used.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// loadAccount reads one row and turns it into a Go account. lock is ""
// for a plain read, or "FOR UPDATE" to lock the row until the
// transaction ends (only meaningful when q is a *sql.Tx).
func loadAccount(ctx context.Context, q querier, id, lock string) (bank.BankAccount, error) {
	var r row
	// lock is one of two constants from this file, never user input, so
	// adding it to the SQL text is safe. Values (id) always go in as $1.
	err := q.QueryRowContext(ctx,
		`SELECT kind, owner, balance_cents, overdraft_cents, frozen
		   FROM accounts WHERE id = $1 `+lock, id,
	).Scan(&r.kind, &r.owner, &r.balance, &r.overdraft, &r.frozen)
	if err != nil {
		return nil, mapErr(err)
	}
	return fromRow(r)
}

// Balance reads only the balance: one column, no Go account needed.
func (s *Store) Balance(ctx context.Context, id string) (int64, error) {
	var balance int64
	err := s.db.QueryRowContext(ctx,
		`SELECT balance_cents FROM accounts WHERE id = $1`, id,
	).Scan(&balance)
	if err != nil {
		return 0, fmt.Errorf("balance %s: %w", id, mapErr(err))
	}
	return balance, nil
}

// Transfer moves money between two accounts in ONE database transaction:
//
//	BEGIN
//	SELECT ... FOR UPDATE   both rows, smaller ID first (no deadlocks)
//	bank.Move               the Go rules, on the fresh, locked values
//	UPDATE x2               write the new balances
//	COMMIT                  both changes at once, or (any error) neither
//
// Another Transfer touching the same accounts waits at the SELECT until
// this one commits, then reads the new balances: no lost updates, even
// across several API processes.
func (s *Store) Transfer(ctx context.Context, fromID, toID string, amount int64) (err error) {
	// One wrap for every error below: a named result plus a deferred
	// func that runs on every return.
	defer func() {
		if err != nil {
			err = fmt.Errorf("transfer %s -> %s: %w", fromID, toID, err)
		}
	}()

	// Cheap checks first: no database work for requests that can't succeed.
	if fromID == toID {
		return bank.ErrSameAccount
	}
	if amount <= 0 {
		return bank.ErrInvalidAmount
	}

	// Slow, cancellable work BEFORE BEGIN: never hold row locks while
	// waiting on another service (every transfer on these accounts would
	// queue behind us). The same rule as Bank.Transfer's mutexes.
	if s.fraud != nil {
		if err := s.fraud(ctx, fromID, toID, amount); err != nil {
			return err
		}
	}

	// The database part may hit a deadlock with some OTHER code that locks
	// the same rows in a different order (e.g. a batch job). Postgres then
	// rolls our transaction back completely: nothing happened, the outcome
	// is KNOWN, so trying again is safe. (Unlike a timeout, where we can't
	// know whether the commit happened.)
	for attempt := 1; ; attempt++ {
		err = s.transferOnce(ctx, fromID, toID, amount)
		if !isPgCode(err, sqlstateDeadlock) {
			return err // success, or any error that a retry won't fix
		}
		if attempt == maxAttempts {
			// Still deadlocking: give up with a "try again later" error,
			// keeping the original in the chain for the logs.
			return fmt.Errorf("%w: deadlock %d times: %w", bank.ErrBusy, attempt, err)
		}
		slog.Warn("transfer deadlock, retrying", "from", fromID, "to", toID, "attempt", attempt)

		// Jitter: a random 10-50ms pause, so the two transactions that just
		// collided don't retry at the same instant and collide again. The
		// select keeps the pause cancellable, like RandomDelayCheck.
		pause := time.Duration(10+rand.IntN(41)) * time.Millisecond
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// transferOnce is ONE attempt: one transaction, from BEGIN to COMMIT.
func (s *Store) transferOnce(ctx context.Context, fromID, toID string, amount int64) error {
	tx, err := s.db.BeginTx(ctx, nil) // nil: the default isolation, READ COMMITTED
	if err != nil {
		return err
	}
	// On EVERY return path, end the transaction: an error leaves it
	// aborted (Demo 6), and only Rollback ends it and frees the
	// connection. After a successful Commit, this does nothing.
	defer tx.Rollback()

	// Never wait long for a lock (Demo 8): a stuck transaction elsewhere
	// must not pile up our requests and exhaust the pool. set_config(...,
	// true) is SET LOCAL: it ends with this transaction, so the connection
	// goes back to the pool unchanged. (SET itself can't take a $1.)
	if _, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout', $1, true)`, lockTimeout); err != nil {
		return err
	}

	// Lock ordering: always the smaller ID first, whatever the direction.
	first, second := fromID, toID
	if toID < fromID {
		first, second = toID, fromID
	}
	locked := make(map[string]bank.BankAccount, 2)
	for _, id := range []string{first, second} {
		acc, err := loadAccount(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err // e.g. ErrAccountNotFound, from mapErr
		}
		locked[id] = acc
	}
	from, to := locked[fromID], locked[toID]

	// The business rules, in Go, on values read UNDER the lock (Demo 4).
	if err := bank.Move(from, to, amount); err != nil {
		return err // e.g. ErrAccountFrozen; the deferred Rollback undoes nothing yet
	}

	if err := saveBalance(ctx, tx, fromID, from); err != nil {
		return err
	}
	if err := saveBalance(ctx, tx, toID, to); err != nil {
		return err
	}
	return tx.Commit()
}

// saveBalance writes an account's (new) balance inside tx.
//
// It does NOT use mapErr: a CHECK violation here (23514) means Go approved
// a balance the database refuses, so the bug is OURS. It must stay a 500,
// not become a 400 "invalid data" blaming the client.
func saveBalance(ctx context.Context, tx *sql.Tx, id string, acc bank.BankAccount) error {
	r, err := toRow(acc)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE accounts SET balance_cents = $1 WHERE id = $2`, r.balance, id)
	if err != nil {
		return err
	}
	// No error does NOT mean a row changed (Demo 5). The row is locked,
	// so this "can't happen"; if it ever does, fail loudly.
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("update %s: %d rows changed, want 1 (err %v)", id, n, err)
	}
	return nil
}

// SQLSTATE codes we translate. They are part of the SQL standard, so they
// stay the same across Postgres versions (see "Appendix A. PostgreSQL
// Error Codes" in the Postgres docs).
const (
	sqlstateUniqueViolation = "23505" // a duplicate primary key or UNIQUE value
	sqlstateCheckViolation  = "23514" // a CHECK constraint said no
	sqlstateDeadlock        = "40P01" // deadlock_detected: we were the victim
	sqlstateLockTimeout     = "55P03" // lock_not_available: lock_timeout ran out
)

const (
	// maxAttempts bounds the deadlock retries: a deadlock that keeps coming
	// back is a bug somewhere (a code path locking in the wrong order), and
	// retrying forever would only hide it and pile up requests.
	maxAttempts = 3
	// lockTimeout is the longest one statement waits for a row lock. A
	// normal transfer holds its locks for a few ms, so only something stuck
	// ever reaches this.
	lockTimeout = "2s"
)

// isPgCode reports whether err (anywhere in its chain) is a Postgres
// error with the given SQLSTATE.
func isPgCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

// mapErr translates database errors into the bank's sentinel errors, so
// callers (like httpapi) can use errors.Is without knowing about SQL.
// Errors it doesn't recognise are returned unchanged (they become 500s).
func mapErr(err error) error {
	// "No row" is not a database failure: the account just isn't there.
	// We REPLACE the error instead of wrapping it: sql.ErrNoRows carries
	// nothing useful, and keeping it would let callers start depending
	// on database/sql.
	if errors.Is(err, sql.ErrNoRows) {
		return bank.ErrAccountNotFound
	}

	// errors.As looks through the chain for a *pgconn.PgError: the error
	// Postgres itself sent back, with its SQLSTATE code.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case sqlstateUniqueViolation:
			// Two %w: errors.Is finds the sentinel AND the original
			// stays in the chain, so the log shows the constraint name.
			return fmt.Errorf("%w: %w", bank.ErrAccountExists, err)
		case sqlstateLockTimeout:
			// We waited too long for a lock: nothing changed, try later.
			return fmt.Errorf("%w: %w", bank.ErrBusy, err)
		case sqlstateCheckViolation:
			// Right for Open (the client sent the bad values). Transfer's
			// UPDATEs don't come through here: see saveBalance.
			return fmt.Errorf("%w: %w", bank.ErrInvalidData, err)
		}
	}
	return err
}
