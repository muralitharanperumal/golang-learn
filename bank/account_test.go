package bank

import (
	"errors"
	"testing"
)

func TestSavingsWithdraw(t *testing.T) {
	tests := []struct {
		name            string
		startingBalance int64
		amount          int64
		wantErr         error // nil means the withdrawal must succeed
		wantBalance     int64 // the balance afterwards, success or not
	}{
		{name: "normal withdrawal", startingBalance: 50000, amount: 2000, wantErr: nil, wantBalance: 48000},
		{name: "exactly the limit", startingBalance: 100000, amount: SavingsWithdrawalLimit, wantErr: nil, wantBalance: 50000},
		{name: "one cent over the limit", startingBalance: 100000, amount: SavingsWithdrawalLimit + 1, wantErr: ErrWithdrawalLimit, wantBalance: 100000},
		{name: "the whole balance", startingBalance: 30000, amount: 30000, wantErr: nil, wantBalance: 0},
		{name: "more than the balance", startingBalance: 30000, amount: 30001, wantErr: ErrInsufficientFunds, wantBalance: 30000},
		{name: "zero", startingBalance: 30000, amount: 0, wantErr: ErrInvalidAmount, wantBalance: 30000},
		{name: "negative", startingBalance: 30000, amount: -100, wantErr: ErrInvalidAmount, wantBalance: 30000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A fresh account for every case, so cases can't affect each other.
			acc := &SavingsAccount{BaseAccount: BaseAccount{Owner: "test", Balance: tt.startingBalance}}

			err := acc.Withdraw(tt.amount)

			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Withdraw(%d) error = %v, want %v", tt.amount, err, tt.wantErr)
			}
			if acc.Balance != tt.wantBalance {
				t.Errorf("after Withdraw(%d): balance = %d, want %d", tt.amount, acc.Balance, tt.wantBalance)
			}
		})
	}
}

func TestCurrentWithdraw(t *testing.T) {
	tests := []struct {
		name            string
		startingBalance int64
		amount          int64
		wantErr         error // nil means the withdrawal must succeed
		wantBalance     int64 // the balance afterwards, success or not
		overdraft       int64
	}{
		{name: "normal withdrawal", startingBalance: 50000, amount: 2000, wantErr: nil, wantBalance: 48000, overdraft: 50000},
		{name: "more than balance + exact overdraft limit", startingBalance: 100000, amount: 150000, wantErr: nil, wantBalance: -50000, overdraft: 50000},
		{name: "one cent over the limit", startingBalance: 100000, amount: 150000 + 1, wantErr: ErrOverdraftLimit, wantBalance: 100000, overdraft: 50000},
		{name: "the whole balance", startingBalance: 30000, amount: 30000, wantErr: nil, wantBalance: 0, overdraft: 50000},
		{name: "more than the balance", startingBalance: 30000, amount: 30001, wantErr: nil, wantBalance: -1, overdraft: 50000},
		{name: "zero", startingBalance: 30000, amount: 0, wantErr: ErrInvalidAmount, wantBalance: 30000, overdraft: 50000},
		{name: "negative", startingBalance: 30000, amount: -100, wantErr: ErrInvalidAmount, wantBalance: 30000, overdraft: 50000},
		{name: "no overdraft allowed", startingBalance: 30000, overdraft: 0, amount: 30001, wantErr: ErrOverdraftLimit, wantBalance: 30000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A fresh account for every case, so cases can't affect each other.
			acc := &CurrentAccount{BaseAccount: BaseAccount{Owner: "test", Balance: tt.startingBalance}, Overdraft: tt.overdraft}

			err := acc.Withdraw(tt.amount)

			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Withdraw(%d) error = %v, want %v", tt.amount, err, tt.wantErr)
			}
			if acc.Balance != tt.wantBalance {
				t.Errorf("after Withdraw(%d): balance = %d, want %d", tt.amount, acc.Balance, tt.wantBalance)
			}
		})
	}
}

func TestInsufficientFundsDetails(t *testing.T) {
	acc := &SavingsAccount{BaseAccount: BaseAccount{Owner: "acc", Balance: 30000}}

	err := acc.Withdraw(30001)

	// 1. The error must contain an *InsufficientFundsError. If not, stop:
	//    the checks below would read fields of a nil pointer and crash.
	var fundsErr *InsufficientFundsError
	if !errors.As(err, &fundsErr) {
		t.Fatalf("Withdraw(30001) error = %v (%T), want an *InsufficientFundsError", err, err)
	}

	// 2. It must carry the right numbers.
	if fundsErr.Needed != 30001 {
		t.Errorf("Needed = %d, want 30001", fundsErr.Needed)
	}
	if fundsErr.Available != 30000 {
		t.Errorf("Available = %d, want 30000", fundsErr.Available)
	}

	// 3. Callers that only check the sentinel must still recognise it
	//    (that's what the Unwrap method is for).
	if !errors.Is(err, ErrInsufficientFunds) {
		t.Errorf("errors.Is(err, ErrInsufficientFunds) = false, want true")
	}
}

func TestStatementIsCopy(t *testing.T) {
	acc := &SavingsAccount{BaseAccount: BaseAccount{Owner: "acc", Balance: 40000}}

	// Setup steps can fail too: check them, and stop if they do.
	if err := acc.Withdraw(2000); err != nil {
		t.Fatalf("setup: Withdraw(2000) error = %v", err)
	}
	if err := acc.Deposit(60000); err != nil {
		t.Fatalf("setup: Deposit(60000) error = %v", err)
	}

	stmt := acc.Statement(10)
	if len(stmt) != 2 {
		t.Fatalf("Statement(10) returned %d transactions, want 2", len(stmt))
	}

	// History holds each transaction's AMOUNT (not the balance afterwards):
	// the first entry is the 20.00 withdrawal.
	want := Transaction{Kind: TxWithdrawal, Amount: 2000}

	stmt[0].Amount = 1 // try to tamper with the statement

	if got := acc.History[0]; got != want {
		t.Errorf("after changing the statement, History[0] = %+v, want %+v (Statement must return a copy)", got, want)
	}
}
