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
	"sync"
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
	return pgstore.New(db, nil), prefix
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

// openAll opens accounts under prefix+name and fails the test on error.
func openAll(t *testing.T, store *pgstore.Store, prefix string, accs map[string]bank.BankAccount) {
	t.Helper()
	for name, acc := range accs {
		if err := store.Open(context.Background(), prefix+name, acc); err != nil {
			t.Fatalf("setup: Open(%s): %v", name, err)
		}
	}
}

// balanceOf reads a balance and fails the test on error.
func balanceOf(t *testing.T, store *pgstore.Store, id string) int64 {
	t.Helper()
	b, err := store.Balance(context.Background(), id)
	if err != nil {
		t.Fatalf("Balance(%s): %v", id, err)
	}
	return b
}

// TestTransferRules: the same rules as the in-memory bank, through the
// database. Every row gets FRESH accounts (its own prefix), so rows
// can't affect each other.
func TestTransferRules(t *testing.T) {
	store, prefix := newTestStore(t)
	ctx := context.Background()

	tests := []struct {
		name     string
		from, to string
		amount   int64
		wantErr  error // nil = must succeed
		wantFrom int64
		wantTo   int64
	}{
		{name: "ok", from: "sav", to: "cur", amount: 2500, wantFrom: 7500, wantTo: 2500},
		{name: "current into overdraft", from: "cur", to: "sav", amount: 4000, wantFrom: -4000, wantTo: 14000},
		{name: "savings limit", from: "sav", to: "cur", amount: 60000, wantErr: bank.ErrWithdrawalLimit, wantFrom: 10000, wantTo: 0},
		{name: "insufficient funds", from: "sav", to: "cur", amount: 20000, wantErr: bank.ErrInsufficientFunds, wantFrom: 10000, wantTo: 0},
		{name: "past overdraft", from: "cur", to: "sav", amount: 5001, wantErr: bank.ErrOverdraftLimit, wantFrom: 0, wantTo: 10000},
		{name: "sender frozen", from: "frz", to: "sav", amount: 100, wantErr: bank.ErrAccountFrozen, wantFrom: 500, wantTo: 10000},
		{name: "receiver frozen", from: "sav", to: "frz", amount: 100, wantErr: bank.ErrAccountFrozen, wantFrom: 10000, wantTo: 500},
		{name: "zero amount", from: "sav", to: "cur", amount: 0, wantErr: bank.ErrInvalidAmount, wantFrom: 10000, wantTo: 0},
		{name: "same account", from: "sav", to: "sav", amount: 100, wantErr: bank.ErrSameAccount, wantFrom: 10000, wantTo: 10000},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := fmt.Sprintf("%s%d-", prefix, i) // fresh accounts for this row
			openAll(t, store, p, map[string]bank.BankAccount{
				"sav": savings("Sam", 10000, false),
				"cur": current("Cal", 0, 5000),
				"frz": savings("Fro", 500, true),
			})

			err := store.Transfer(ctx, p+tt.from, p+tt.to, tt.amount)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("Transfer: unexpected error %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("Transfer: error = %v, want %v", err, tt.wantErr)
			}
			// On every error the transaction must have been rolled back:
			// both balances exactly as they started.
			if got := balanceOf(t, store, p+tt.from); got != tt.wantFrom {
				t.Errorf("from balance = %d, want %d", got, tt.wantFrom)
			}
			if got := balanceOf(t, store, p+tt.to); got != tt.wantTo {
				t.Errorf("to balance = %d, want %d", got, tt.wantTo)
			}
		})
	}

	t.Run("unknown account", func(t *testing.T) {
		p := prefix + "u-"
		openAll(t, store, p, map[string]bank.BankAccount{"sav": savings("Sam", 10000, false)})
		for _, dir := range [][2]string{{"sav", "nope"}, {"nope", "sav"}} {
			err := store.Transfer(ctx, p+dir[0], p+dir[1], 100)
			if !errors.Is(err, bank.ErrAccountNotFound) {
				t.Errorf("%s -> %s: error = %v, want ErrAccountNotFound", dir[0], dir[1], err)
			}
		}
		if got := balanceOf(t, store, p+"sav"); got != 10000 {
			t.Errorf("sav balance = %d, want 10000 (unchanged)", got)
		}
	})
}

// TestTransferConcurrentDrain: the lost-update test. 100 transfers of 1.00
// race to drain an account holding 50.00. Exactly 50 may succeed: every
// success must be counted, and no money may be paid out twice.
func TestTransferConcurrentDrain(t *testing.T) {
	store, prefix := newTestStore(t)
	openAll(t, store, prefix, map[string]bank.BankAccount{
		"src": current("Src", 5000, 0), // current: no 500.00 limit in the way
		"dst": current("Dst", 0, 0),
	})

	const n, amount = 100, 100
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		succeeded int
		refused   int
		other     []error
	)
	for range n {
		wg.Go(func() {
			err := store.Transfer(context.Background(), prefix+"src", prefix+"dst", amount)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, bank.ErrOverdraftLimit):
				refused++
			default:
				other = append(other, err)
			}
		})
	}
	wg.Wait()

	for _, err := range other {
		t.Errorf("unexpected error: %v", err)
	}
	if succeeded != 50 || refused != 50 {
		t.Errorf("succeeded = %d, refused = %d, want 50 and 50", succeeded, refused)
	}
	src, dst := balanceOf(t, store, prefix+"src"), balanceOf(t, store, prefix+"dst")
	if src != 5000-int64(succeeded)*amount || dst != int64(succeeded)*amount {
		t.Errorf("src = %d, dst = %d after %d successful transfers of %d: money was lost or created",
			src, dst, succeeded, amount)
	}
	t.Logf("succeeded=%d refused=%d src=%d dst=%d", succeeded, refused, src, dst)
}

// TestTransferConcurrentBothWays: 200 transfers in BOTH directions at once.
// Checks the exact books (every success counted on both sides), the
// total, and that lock ordering means no deadlocks.
func TestTransferConcurrentBothWays(t *testing.T) {
	store, prefix := newTestStore(t)
	openAll(t, store, prefix, map[string]bank.BankAccount{
		"a": current("Ann", 10000, 0),
		"b": current("Ben", 10000, 0),
	})

	const n, amount = 200, 300
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		aToB, bToA int // successful transfers per direction
		refused    int
		unexpected []error
	)
	for i := range n {
		from, to := "a", "b"
		if i%2 == 1 {
			from, to = "b", "a"
		}
		wg.Go(func() {
			err := store.Transfer(context.Background(), prefix+from, prefix+to, amount)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && from == "a":
				aToB++
			case err == nil:
				bToA++
			case errors.Is(err, bank.ErrOverdraftLimit):
				refused++ // fine: that side ran dry for a moment
			default:
				unexpected = append(unexpected, err) // e.g. a deadlock (40P01)
			}
		})
	}
	wg.Wait()

	for _, err := range unexpected {
		t.Errorf("unexpected error: %v", err)
	}
	a, b := balanceOf(t, store, prefix+"a"), balanceOf(t, store, prefix+"b")
	wantA := 10000 - int64(aToB)*amount + int64(bToA)*amount
	wantB := 10000 + int64(aToB)*amount - int64(bToA)*amount
	if a != wantA || b != wantB {
		t.Errorf("a = %d, b = %d, want %d and %d (from %d a->b and %d b->a)", a, b, wantA, wantB, aToB, bToA)
	}
	if a+b != 20000 {
		t.Errorf("total = %d, want 20000", a+b)
	}
	t.Logf("a->b=%d b->a=%d refused=%d a=%d b=%d", aToB, bToA, refused, a, b)
}

// waitForLockWait polls until some session in the database is waiting for
// a lock, so a test knows the other side has reached its wait.
func waitForLockWait(t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity
		                     WHERE wait_event_type = 'Lock' AND datname = current_database()`).Scan(&n)
		if err != nil {
			t.Fatalf("pg_stat_activity: %v", err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("nobody started waiting for a lock within 5s")
}

// TestTransferRetriesDeadlock builds a REAL deadlock between Transfer and
// "other code" that locks the same two rows in the opposite order, and
// checks that Transfer retries and succeeds exactly once.
func TestTransferRetriesDeadlock(t *testing.T) {
	store, prefix := newTestStore(t)
	a, b := prefix+"a", prefix+"b" // a < b, so Transfer locks a first
	openAll(t, store, prefix, map[string]bank.BankAccount{
		"a": current("Ann", 10000, 0),
		"b": current("Ben", 10000, 0),
	})
	other := connect(t, envOr("PGSTORE_TEST_ADMIN_DSN", defaultAdminDSN))
	ctx := context.Background()

	// "Other code" (think: a batch job) locks b FIRST.
	tx, err := other.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Make the victim predictable: this side looks for deadlocks only after
	// 10s, so Transfer (1s, the default) always finds the cycle first and is
	// the one rolled back. Only a superuser may change deadlock_timeout.
	mustExec(t, tx, `SET LOCAL deadlock_timeout = '10s'`)
	mustExec(t, tx, `UPDATE accounts SET balance_cents = balance_cents WHERE id = $1`, b)

	// Transfer a -> b: locks a, then waits for b (held by tx).
	done := make(chan error, 1) // buffered: the goroutine can't leak if the test stops early
	start := time.Now()
	go func() { done <- store.Transfer(ctx, a, b, 100) }()
	waitForLockWait(t, other)

	// Now tx wants a, which Transfer holds: the cycle is complete. This
	// blocks until Postgres rolls Transfer's first attempt back (~1s).
	mustExec(t, tx, `UPDATE accounts SET balance_cents = balance_cents WHERE id = $1`, a)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Transfer's second attempt gets both locks and succeeds.
	if err := <-done; err != nil {
		t.Fatalf("Transfer: %v (want success after a retry)", err)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("took %v: under deadlock_timeout (1s), so no deadlock really happened", elapsed)
	}
	// Exactly ONE transfer of 1.00, not zero and not two.
	if got := balanceOf(t, store, a); got != 9900 {
		t.Errorf("a = %d, want 9900", got)
	}
	if got := balanceOf(t, store, b); got != 10100 {
		t.Errorf("b = %d, want 10100", got)
	}
}

// TestTransferLockTimeout: a lock held for too long elsewhere gives
// ErrBusy after lock_timeout (2s), instead of waiting forever.
func TestTransferLockTimeout(t *testing.T) {
	store, prefix := newTestStore(t)
	a, b := prefix+"a", prefix+"b"
	openAll(t, store, prefix, map[string]bank.BankAccount{
		"a": current("Ann", 10000, 0),
		"b": current("Ben", 10000, 0),
	})
	other := connect(t, envOr("PGSTORE_TEST_ADMIN_DSN", defaultAdminDSN))
	ctx := context.Background()

	// Something holds a's lock and doesn't let go (a stuck transaction).
	tx, err := other.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	mustExec(t, tx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, a)

	start := time.Now()
	err = store.Transfer(ctx, a, b, 100)
	elapsed := time.Since(start)

	if !errors.Is(err, bank.ErrBusy) {
		t.Fatalf("error = %v, want ErrBusy", err)
	}
	if elapsed < 2*time.Second || elapsed > 4*time.Second {
		t.Errorf("gave up after %v, want about 2s (lock_timeout)", elapsed)
	}
	tx.Rollback() // let go, so we can check the balances
	if got := balanceOf(t, store, a); got != 10000 {
		t.Errorf("a = %d, want 10000 (unchanged)", got)
	}
	t.Logf("gave up after %v: %v", elapsed.Round(time.Millisecond), err)
}

func mustExec(t *testing.T, tx *sql.Tx, query string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}
