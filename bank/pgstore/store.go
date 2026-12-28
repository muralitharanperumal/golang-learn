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
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	// Registers the "pgx" driver with database/sql (see cmd/dbcheck).
	_ "github.com/jackc/pgx/v5/stdlib"
)

// Store reads and writes accounts in Postgres. Safe for use by many
// goroutines, because *sql.DB is.
type Store struct {
	db *sql.DB
}

// New wraps a pool the caller owns: the caller opens it and closes it.
func New(db *sql.DB) *Store {
	return &Store{db: db}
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
	var r row
	err := s.db.QueryRowContext(ctx,
		`SELECT kind, owner, balance_cents, overdraft_cents, frozen
		   FROM accounts WHERE id = $1`, id,
	).Scan(&r.kind, &r.owner, &r.balance, &r.overdraft, &r.frozen)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", id, mapErr(err))
	}

	acc, err := fromRow(r)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", id, err)
	}
	return acc, nil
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

// ErrNotImplemented is returned by Transfer until Part 3 writes it.
var ErrNotImplemented = errors.New("not implemented yet")

// Transfer is a placeholder so Store satisfies httpapi.Store. Part 3
// replaces it with a real SQL transaction (BEGIN, SELECT ... FOR UPDATE,
// the Go rules, UPDATE, COMMIT). Until then, POST /transfers is a 500.
func (s *Store) Transfer(ctx context.Context, fromID, toID string, amount int64) error {
	return fmt.Errorf("transfer %s -> %s: %w", fromID, toID, ErrNotImplemented)
}

// SQLSTATE codes we translate. They are part of the SQL standard, so they
// stay the same across Postgres versions (see "Appendix A. PostgreSQL
// Error Codes" in the Postgres docs).
const (
	sqlstateUniqueViolation = "23505" // a duplicate primary key or UNIQUE value
	sqlstateCheckViolation  = "23514" // a CHECK constraint said no
)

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
		case sqlstateCheckViolation:
			return fmt.Errorf("%w: %w", bank.ErrInvalidData, err)
		}
	}
	return err
}
