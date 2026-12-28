package bank

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestBank builds a fresh bank with three known accounts.
// Call it once per test row so rows can't affect each other.
func newTestBank(t *testing.T, fraud FraudChecker) (*Bank, *SavingsAccount, *CurrentAccount, *SavingsAccount) {
	t.Helper() // a failure here is reported at the caller's line

	b := NewBank(fraud) // nil = no fraud check

	sav := &SavingsAccount{BaseAccount: BaseAccount{Owner: "sav", Balance: 100000}}
	cur := &CurrentAccount{BaseAccount: BaseAccount{Owner: "cur", Balance: 20000}, Overdraft: 0}
	// Frozen is now a field: a frozen SAVINGS account, like Carol in the DB.
	frz := &SavingsAccount{BaseAccount: BaseAccount{Owner: "frz", Balance: 0, Frozen: true}}

	accounts := map[string]BankAccount{
		"sav": sav,
		"cur": cur,
		"frz": frz,
	}
	for id, acc := range accounts {
		if err := b.Open(context.Background(), id, acc); err != nil {
			t.Fatalf("setup: Open(%q) error = %v", id, err)
		}
	}

	return b, sav, cur, frz
}

func TestBankTransfer(t *testing.T) {
	tests := []struct {
		name     string
		from, to string
		amount   int64
		wantErr  error
		wantFrom int64 // sender's balance after
		wantTo   int64 // receiver's balance after
	}{
		// Starting balances (from newTestBank): sav 100000, cur 20000 (no overdraft), frz 0.
		{name: "success sav -> cur", from: "sav", to: "cur", amount: 30000,
			wantErr: nil, wantFrom: 70000, wantTo: 50000},
		{name: "exactly the savings limit", from: "sav", to: "cur", amount: SavingsWithdrawalLimit,
			wantErr: nil, wantFrom: 50000, wantTo: 70000},
		{name: "same account", from: "sav", to: "sav", amount: 1000,
			wantErr: ErrSameAccount, wantFrom: 100000, wantTo: 100000},
		{name: "unknown receiver", from: "sav", to: "nope", amount: 1000,
			wantErr: ErrAccountNotFound, wantFrom: 100000},
		{name: "unknown sender", from: "nope", to: "sav", amount: 1000,
			wantErr: ErrAccountNotFound, wantTo: 100000},
		{name: "zero amount", from: "sav", to: "cur", amount: 0,
			wantErr: ErrInvalidAmount, wantFrom: 100000, wantTo: 20000},
		{name: "over the savings limit", from: "sav", to: "cur", amount: SavingsWithdrawalLimit + 1,
			wantErr: ErrWithdrawalLimit, wantFrom: 100000, wantTo: 20000},
		{name: "current has no overdraft", from: "cur", to: "sav", amount: 20001,
			wantErr: ErrOverdraftLimit, wantFrom: 20000, wantTo: 100000},
		// The important one: the withdrawal succeeds, the deposit fails, and the
		// compensation must put the money back.
		{name: "receiver frozen is rolled back", from: "cur", to: "frz", amount: 5000,
			wantErr: ErrAccountFrozen, wantFrom: 20000, wantTo: 0},
		// New with frozen-as-a-field: money can't LEAVE a frozen account
		// either. frz has 0, so this also proves frozen is checked BEFORE
		// the balance (otherwise: insufficient funds).
		{name: "sender frozen", from: "frz", to: "sav", amount: 100,
			wantErr: ErrAccountFrozen, wantFrom: 0, wantTo: 100000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, sav, cur, frz := newTestBank(t, nil)

			// Look up a balance by ID. The pointers point at the SAME accounts
			// the bank holds, so the test sees the real balances.
			balances := map[string]*BaseAccount{
				"sav": &sav.BaseAccount,
				"cur": &cur.BaseAccount,
				"frz": &frz.BaseAccount,
			}

			err := b.Transfer(context.Background(), tc.from, tc.to, tc.amount)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Transfer(%s -> %s, %d) error = %v, want %v",
					tc.from, tc.to, tc.amount, err, tc.wantErr)
			}

			// Skip IDs that don't exist (the "nope" rows): there's no balance to check.
			if acc, ok := balances[tc.from]; ok && acc.Balance != tc.wantFrom {
				t.Errorf("%s balance = %d, want %d", tc.from, acc.Balance, tc.wantFrom)
			}
			if acc, ok := balances[tc.to]; ok && acc.Balance != tc.wantTo {
				t.Errorf("%s balance = %d, want %d", tc.to, acc.Balance, tc.wantTo)
			}

			// Invariant: a transfer moves money, it never creates or destroys it.
			var total int64
			for _, acc := range balances {
				total += acc.Balance
			}
			if total != 120000 {
				t.Errorf("total money = %d, want 120000 (money created or lost)", total)
			}
		})
	}
}

// TestConcurrentTransfers hammers the bank from many goroutines at once.
// Run it with -race: the race detector checks the locking, and the total
// checks the money.
func TestConcurrentTransfers(t *testing.T) {
	b, sav, cur, _ := newTestBank(t, nil)
	const workers = 200

	var wg sync.WaitGroup
	var ok, failed atomic.Int64 // atomic: many goroutines update these at once

	for i := range workers {
		wg.Go(func() {
			// 1/3 go sav -> cur, 2/3 go cur -> sav: both lock orders get used
			// (a lock-ordering bug would deadlock), and cur (only 20000) runs
			// dry, so some transfers must fail.
			from, to := "sav", "cur"
			if i%3 != 0 {
				from, to = "cur", "sav"
			}
			err := b.Transfer(context.Background(), from, to, 1500)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrOverdraftLimit), errors.Is(err, ErrInsufficientFunds):
				failed.Add(1) // expected business failure: not enough money at that moment
			default:
				t.Errorf("unexpected error: %v", err) // t.Errorf is safe from goroutines; t.Fatalf is not
			}
		})
	}
	wg.Wait() // after this, every goroutine has finished: safe to read without locks

	if got := ok.Load() + failed.Load(); got != workers {
		t.Errorf("finished %d transfers, want %d", got, workers)
	}

	total, err := b.Total("sav", "cur", "frz")
	if err != nil {
		t.Fatalf("Total error = %v", err)
	}
	if total != 120000 {
		t.Errorf("total = %d, want 120000 (sav %d, cur %d)", total, sav.Balance, cur.Balance)
	}
	t.Logf("%d ok, %d failed, sav %d, cur %d", ok.Load(), failed.Load(), sav.Balance, cur.Balance)
}

// blockingFraudCheck is a fake FraudChecker for tests: it never finishes on
// its own, and returns only when the caller's context is canceled or times out.
// It has the same signature as FraudChecker, so it can be passed to NewBank.
func blockingFraudCheck(ctx context.Context, fromID, toID string, amount int64) error {
	<-ctx.Done()     // wait here until the context ends
	return ctx.Err() // context.DeadlineExceeded or context.Canceled
}

func TestTransferTimeout(t *testing.T) {
	// Wrap the fake so we can see that Transfer really called it.
	called := false
	fraud := func(ctx context.Context, fromID, toID string, amount int64) error {
		called = true
		return blockingFraudCheck(ctx, fromID, toID, amount)
	}
	b, sav, cur, _ := newTestBank(t, fraud)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := b.Transfer(ctx, "sav", "cur", 1000)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Transfer error = %v, want %v", err, context.DeadlineExceeded)
	}
	// No race: Transfer calls fraud in THIS goroutine, so the write is done
	// before Transfer returns.
	if !called {
		t.Error("fraud check was never called: the timeout came from somewhere else")
	}
	// The timeout must stop the wait promptly, not hang.
	if elapsed > time.Second {
		t.Errorf("Transfer took %v, want it to return soon after the 10ms timeout", elapsed)
	}

	// The timeout happened before any money moved.
	if sav.Balance != 100000 {
		t.Errorf("sav balance = %d, want 100000 (unchanged)", sav.Balance)
	}
	if cur.Balance != 20000 {
		t.Errorf("cur balance = %d, want 20000 (unchanged)", cur.Balance)
	}
}
