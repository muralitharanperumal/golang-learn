package bank

import (
	"fmt"
	"slices"
	"sync"
)

// TxKind is a named string type, so only the constants below are used
// and a typo like "withdrawl" can't slip in unnoticed.
type TxKind string

const (
	TxDeposit    TxKind = "deposit"
	TxWithdrawal TxKind = "withdrawal"
)

type Transaction struct {
	Kind   TxKind
	Amount int64 // in cents
}

// BankAccount is what every account type provides. The lowercase methods
// can only be implemented and called inside this package ("sealed").
type BankAccount interface {
	Describe() string
	Deposit(amount int64) error
	Withdraw(amount int64) error

	// Internal, used by Bank.Transfer and Bank.Total.
	// An interface can only list methods, never fields, so Bank can't
	// write from.mu.Lock(): these methods are how it reaches the lock.
	lock()
	unlock()
	owner() string
	balanceLocked() int64              // caller must hold the lock
	depositLocked(amount int64) error  // caller must hold the lock
	withdrawLocked(amount int64) error // caller must hold the lock
}

// BaseAccount holds what every account shares. Balance is in cents.
type BaseAccount struct {
	mu      sync.Mutex
	Owner   string
	Balance int64
	// Frozen is STATE, not a type: any kind of account can be frozen and
	// unfrozen at any time. A frozen account accepts no deposits and no
	// withdrawals (so no transfers in or out).
	Frozen  bool
	History []Transaction
}

// Written once here; embedding gives them to every account type.
func (b *BaseAccount) lock()         { b.mu.Lock() }
func (b *BaseAccount) unlock()       { b.mu.Unlock() }
func (b *BaseAccount) owner() string { return b.Owner }

// caller must hold b.mu
func (b *BaseAccount) balanceLocked() int64 { return b.Balance }

// Freeze stops all money movement on the account until Unfreeze.
func (b *BaseAccount) Freeze() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Frozen = true
}

// Unfreeze allows money movement again.
func (b *BaseAccount) Unfreeze() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Frozen = false
}

// checkActive is the ONE place the frozen rule lives. Every kind's
// depositLocked and withdrawLocked must call it.
// caller must hold b.mu
func (b *BaseAccount) checkActive() error {
	if b.Frozen {
		return ErrAccountFrozen
	}
	return nil
}

// frozenTag adds " (frozen)" to Describe output.
// caller must hold b.mu
func (b *BaseAccount) frozenTag() string {
	if b.Frozen {
		return " (frozen)"
	}
	return ""
}

// record appends to the history. Call it only after a successful change.
// caller must hold b.mu
func (b *BaseAccount) record(kind TxKind, amount int64) {
	b.History = append(b.History, Transaction{Kind: kind, Amount: amount})
}

// Statement returns the last n transactions as a COPY. Returning
// b.History[start:] directly would share the backing array, so a caller
// could change the account's real history through it.
func (b *BaseAccount) Statement(n int) []Transaction {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 {
		return []Transaction{}
	}
	start := max(len(b.History)-n, 0) // n bigger than the history: return all of it
	return slices.Clone(b.History[start:])
}

// caller must hold b.mu
func (b *BaseAccount) depositLocked(amount int64) error {
	if amount <= 0 {
		return ErrInvalidAmount
	}
	if err := b.checkActive(); err != nil {
		return err
	}
	b.Balance += amount
	b.record(TxDeposit, amount)
	return nil
}

// caller must hold b.mu
func (b *BaseAccount) withdrawLocked(amount int64) error {
	if amount <= 0 {
		return ErrInvalidAmount
	}
	if err := b.checkActive(); err != nil {
		return err
	}
	if amount > b.Balance {
		return &InsufficientFundsError{Needed: amount, Available: b.Balance}
	}
	b.Balance -= amount
	b.record(TxWithdrawal, amount)
	return nil
}

func (b *BaseAccount) Deposit(amount int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.depositLocked(amount)
}

func (b *BaseAccount) Withdraw(amount int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.withdrawLocked(amount)
}

// SavingsAccount allows at most 500.00 per withdrawal.
type SavingsAccount struct {
	BaseAccount
}

// SavingsWithdrawalLimit is the most a savings account can withdraw at once.
const SavingsWithdrawalLimit = 50000 // 500.00

// caller must hold s.mu
func (s *SavingsAccount) withdrawLocked(amount int64) error {
	if amount <= 0 {
		return ErrInvalidAmount
	}
	// Savings has its OWN withdrawLocked (it overrides BaseAccount's), so
	// it must check frozen itself: the promoted one never runs here.
	if err := s.checkActive(); err != nil {
		return err
	}
	if amount > SavingsWithdrawalLimit {
		return ErrWithdrawalLimit
	}
	if amount > s.Balance {
		return &InsufficientFundsError{Needed: amount, Available: s.Balance}
	}
	s.Balance -= amount
	s.record(TxWithdrawal, amount) // promoted from the embedded BaseAccount
	return nil
}

func (s *SavingsAccount) Withdraw(amount int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withdrawLocked(amount)
}

func (s *SavingsAccount) Describe() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("Savings %s : %s%s", s.Owner, FormatCents(s.Balance), s.frozenTag())
}

// CurrentAccount may go negative, down to -Overdraft.
type CurrentAccount struct {
	BaseAccount
	Overdraft int64
}

// caller must hold c.mu
func (c *CurrentAccount) withdrawLocked(amount int64) error {
	if amount <= 0 {
		return ErrInvalidAmount
	}
	// Same as savings: an override must check frozen itself.
	if err := c.checkActive(); err != nil {
		return err
	}
	balanceAfter := c.Balance - amount
	if balanceAfter < -c.Overdraft {
		return ErrOverdraftLimit
	}
	c.Balance = balanceAfter
	c.record(TxWithdrawal, amount)
	return nil
}

func (c *CurrentAccount) Withdraw(amount int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.withdrawLocked(amount)
}

func (c *CurrentAccount) Describe() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("Current %s : %s%s", c.Owner, FormatCents(c.Balance), c.frozenTag())
}

// Transfer moves money between two accounts WITHOUT isolation: each step
// locks on its own, so others can see the money "in flight". Prefer
// Bank.Transfer, which holds both locks.
func Transfer(from, to BankAccount, amount int64) error {
	// Validate first, before changing anything, so the deposit below
	// cannot fail for a bad amount after the money has already left.
	if amount <= 0 {
		return fmt.Errorf("transfer of %s: %w", FormatCents(amount), ErrInvalidAmount)
	}

	if err := from.Withdraw(amount); err != nil {
		return fmt.Errorf("transfer from %s: %w", from.Describe(), err)
	}

	if err := to.Deposit(amount); err != nil {
		// Compensating action: put the money back.
		if rollbackErr := from.Deposit(amount); rollbackErr != nil {
			// Worst case: the money is out of "from" and not in "to".
			return fmt.Errorf("transfer to %s: %w (rollback failed: %w)", to.Describe(), err, rollbackErr)
		}
		return fmt.Errorf("transfer to %s (rolled back): %w", to.Describe(), err)
	}
	return nil
}

// Move applies a transfer's business rules (amount, frozen, savings
// limit, overdraft) to two accounts that NO other goroutine can reach,
// such as fresh copies loaded from a database whose rows the caller has
// already locked. The database lock gives the isolation; Move gives the
// rules, exactly the same ones Bank.Transfer uses. On error, neither
// account is changed.
//
// It still takes the two Go locks, so the "caller must hold the lock"
// rule of transferLocked stays true. Nobody else has these values, so the
// locks never wait, and their order doesn't matter.
func Move(from, to BankAccount, amount int64) error {
	from.lock()
	defer from.unlock()
	to.lock()
	defer to.unlock()
	return transferLocked(from, to, amount)
}

// transferLocked does the money movement. The caller must already hold
// BOTH accounts' locks, so it uses the ...Locked methods (the normal
// Withdraw/Deposit would try to lock again and deadlock), and owner()
// instead of Describe() (Describe locks too).
func transferLocked(from, to BankAccount, amount int64) error {
	if amount <= 0 {
		return fmt.Errorf("transfer of %s: %w", FormatCents(amount), ErrInvalidAmount)
	}

	// Called through the interface, so each type's own rules apply
	// (savings limit, overdraft, frozen...).
	if err := from.withdrawLocked(amount); err != nil {
		return fmt.Errorf("transfer from %s: %w", from.owner(), err)
	}

	if err := to.depositLocked(amount); err != nil {
		// Compensating action. Nobody could see the money missing in
		// between, because we still hold both locks.
		if rollbackErr := from.depositLocked(amount); rollbackErr != nil {
			return fmt.Errorf("transfer to %s: %w (rollback failed: %w)", to.owner(), err, rollbackErr)
		}
		return fmt.Errorf("transfer to %s (rolled back): %w", to.owner(), err)
	}
	return nil
}

// PayBill only returns the error; the caller decides how to report it.
func PayBill(account BankAccount, amount int64) error {
	if err := account.Withdraw(amount); err != nil {
		return fmt.Errorf("pay bill of %s: %w", FormatCents(amount), err)
	}
	return nil
}
