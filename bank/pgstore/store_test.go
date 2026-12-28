// Integration tests: they talk to a REAL Postgres (the Docker bank-db).
// When the database isn't reachable they SKIP, so `go test ./...` still
// passes on a machine without Docker.
//
//	docker compose up -d                 # from bank/
//	go test -v -count=1 ./pgstore
package pgstore_test

import (
	"bank"
	"bank/pgstore"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

// The app connects as the limited bank_app user, like production.
// Cleanup needs DELETE, which bank_app doesn't have (least privilege), so
// the tests also open an ADMIN connection, used for nothing else.
const (
	defaultDSN      = "postgres://bank_app:bank_app@localhost:5434/bank"
	defaultAdminDSN = "postgres://bank:bank@localhost:5434/bank"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// connect opens a pool, or SKIPS the test if the database isn't there.
func connect(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	db, err := pgstore.Connect(ctx, dsn)
	if err != nil {
		t.Skipf("no test database (start it with `docker compose up -d`): %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// newTestStore returns a store and a prefix that is unique to this test.
// Every account the test opens must start with the prefix: at the end,
// cleanup deletes exactly those rows, and never the seed data.
func newTestStore(t *testing.T) (*pgstore.Store, string) {
	t.Helper()
	db := connect(t, envOr("PGSTORE_TEST_DSN", defaultDSN))
	admin := connect(t, envOr("PGSTORE_TEST_ADMIN_DSN", defaultAdminDSN))

	// "-" and not "_": in LIKE, _ is a wildcard that matches any character.
	prefix := fmt.Sprintf("t%d-", time.Now().UnixNano())

	// Cleanups run in REVERSE order of registration (like defer), so this
	// one runs BEFORE the db.Close cleanups that connect registered.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := admin.ExecContext(ctx, `DELETE FROM accounts WHERE id LIKE $1`, prefix+"%")
		if err != nil {
			t.Errorf("cleanup: %v", err)
			return
		}
		n, _ := res.RowsAffected()
		t.Logf("cleanup: deleted %d test row(s)", n)
	})
	return pgstore.New(db), prefix
}

func savings(owner string, balance int64, frozen bool) *bank.SavingsAccount {
	return &bank.SavingsAccount{BaseAccount: bank.BaseAccount{Owner: owner, Balance: balance, Frozen: frozen}}
}

func current(owner string, balance, overdraft int64) *bank.CurrentAccount {
	return &bank.CurrentAccount{BaseAccount: bank.BaseAccount{Owner: owner, Balance: balance}, Overdraft: overdraft}
}

// TestOpenGetRoundTrip: what Open saves, Get gives back, with the right Go type.
func TestOpenGetRoundTrip(t *testing.T) {
	store, prefix := newTestStore(t)
	ctx := context.Background()

	tests := []struct {
		name string
		acc  bank.BankAccount
	}{
		{"savings", savings("Dave", 2500, false)},
		{"savings frozen", savings("Fay", 100, true)},
		{"current overdrawn", current("Erin", -4000, 5000)},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := fmt.Sprintf("%s%d", prefix, i)
			if err := store.Open(ctx, id, tt.acc); err != nil {
				t.Fatalf("Open: %v", err)
			}
			got, err := store.Get(ctx, id)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}

			// The fields are read without the lock: fine here, because no
			// other goroutine has these values.
			var wantBalance int64
			switch want := tt.acc.(type) {
			case *bank.SavingsAccount:
				g, ok := got.(*bank.SavingsAccount)
				if !ok {
					t.Fatalf("Get returned %T, want *bank.SavingsAccount", got)
				}
				checkBase(t, &g.BaseAccount, &want.BaseAccount)
				wantBalance = want.Balance
			case *bank.CurrentAccount:
				g, ok := got.(*bank.CurrentAccount)
				if !ok {
					t.Fatalf("Get returned %T, want *bank.CurrentAccount", got)
				}
				checkBase(t, &g.BaseAccount, &want.BaseAccount)
				if g.Overdraft != want.Overdraft {
					t.Errorf("Overdraft = %d, want %d", g.Overdraft, want.Overdraft)
				}
				wantBalance = want.Balance
			}

			balance, err := store.Balance(ctx, id)
			if err != nil {
				t.Fatalf("Balance: %v", err)
			}
			if balance != wantBalance {
				t.Errorf("Balance = %d, want %d", balance, wantBalance)
			}
		})
	}
}

// checkBase compares the shared fields. It takes pointers so the mutex
// inside BaseAccount isn't copied (go vet: copylocks).
func checkBase(t *testing.T, got, want *bank.BaseAccount) {
	t.Helper()
	if got.Owner != want.Owner || got.Balance != want.Balance || got.Frozen != want.Frozen {
		t.Errorf("got {Owner:%q Balance:%d Frozen:%v}, want {Owner:%q Balance:%d Frozen:%v}",
			got.Owner, got.Balance, got.Frozen, want.Owner, want.Balance, want.Frozen)
	}
}

// TestNotFound: a missing row is bank.ErrAccountNotFound, and database/sql's
// own error does NOT leak out.
func TestNotFound(t *testing.T) {
	store, prefix := newTestStore(t)
	ctx := context.Background()
	id := prefix + "missing"

	_, err := store.Get(ctx, id)
	checkNotFound(t, "Get", err)

	_, err = store.Balance(ctx, id)
	checkNotFound(t, "Balance", err)
}

func checkNotFound(t *testing.T, op string, err error) {
	t.Helper()
	if !errors.Is(err, bank.ErrAccountNotFound) {
		t.Errorf("%s: error = %v, want ErrAccountNotFound", op, err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		t.Errorf("%s: sql.ErrNoRows leaked out of pgstore", op)
	}
}

// TestOpenDuplicate: the second Open fails, and the first account is untouched.
func TestOpenDuplicate(t *testing.T) {
	store, prefix := newTestStore(t)
	ctx := context.Background()
	id := prefix + "dup"

	if err := store.Open(ctx, id, savings("First", 1000, false)); err != nil {
		t.Fatalf("first Open: %v", err)
	}
	err := store.Open(ctx, id, savings("Second", 9999, false))
	if !errors.Is(err, bank.ErrAccountExists) {
		t.Fatalf("second Open: error = %v, want ErrAccountExists", err)
	}

	balance, err := store.Balance(ctx, id)
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if balance != 1000 {
		t.Errorf("Balance = %d, want 1000 (the first account must be unchanged)", balance)
	}
}

// TestOpenInvalid: bad accounts are refused, either by our Go code or by
// the table's CHECK constraints, and both come out as ErrInvalidData.
func TestOpenInvalid(t *testing.T) {
	store, prefix := newTestStore(t)
	ctx := context.Background()
	var typedNil *bank.SavingsAccount

	tests := []struct {
		name  string
		id    string
		acc   bank.BankAccount
		where string // who refuses it: for the reader, not checked
	}{
		{"nil account", prefix + "a", nil, "Go: toRow"},
		{"typed nil", prefix + "b", typedNil, "Go: toRow"},
		{"savings negative", prefix + "c", savings("Zed", -100, false), "CHECK balance_within_overdraft"},
		{"current past overdraft", prefix + "d", current("Zed", -6000, 5000), "CHECK balance_within_overdraft"},
		{"negative overdraft", prefix + "e", current("Zed", 0, -1), "CHECK overdraft_cents >= 0"},
		{"blank owner", prefix + "f", savings("   ", 0, false), "CHECK btrim(owner) <> ''"},
		{"bad id", prefix + "has space", savings("Zed", 0, false), "CHECK id format"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := store.Open(ctx, tt.id, tt.acc)
			if !errors.Is(err, bank.ErrInvalidData) {
				t.Errorf("Open: error = %v, want ErrInvalidData (from %s)", err, tt.where)
			}
		})
	}
}

// TestContextCanceled: the ctx really reaches the database call.
func TestContextCanceled(t *testing.T) {
	store, _ := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // canceled before we even start

	_, err := store.Get(ctx, "acc-01")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Get with a canceled ctx: error = %v, want context.Canceled", err)
	}
}
