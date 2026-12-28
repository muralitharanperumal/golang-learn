package bank

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"
)

// FraudChecker decides whether a transfer may go ahead. It may be slow
// (it stands for a call to another service), so it must respect ctx.
//
// It's a parameter of NewBank instead of being hard-coded, so tests can
// pass a fast, predictable one instead of a random delay.
type FraudChecker func(ctx context.Context, fromID, toID string, amount int64) error

// RandomDelayCheck simulates a slow external fraud service: it approves
// every transfer, after a random delay of up to maxDelay.
func RandomDelayCheck(maxDelay time.Duration) FraudChecker {
	return func(ctx context.Context, fromID, toID string, amount int64) error {
		var d time.Duration
		if maxDelay > 0 {
			d = time.Duration(rand.Int64N(int64(maxDelay)))
		}
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return fmt.Errorf("fraud check: %w", ctx.Err())
		}
	}
}

// Bank keeps accounts by ID. Safe for use by many goroutines.
type Bank struct {
	mu         sync.RWMutex
	accounts   map[string]BankAccount
	fraudCheck FraudChecker
}

// NewBank creates a Bank that is ready to use. fraud may be nil, which
// means transfers are not fraud-checked.
func NewBank(fraud FraudChecker) *Bank {
	return &Bank{
		accounts:   make(map[string]BankAccount),
		fraudCheck: fraud,
	}
}

// Balance returns an account's balance in cents. It's the public way for
// other packages (like httpapi) to read a balance: they can't call the
// lowercase lock()/balanceLocked() methods.
//
// ctx is unused by the in-memory bank (nothing here can block for long),
// but it's part of the signature so Bank and pgstore.Store have the same
// methods: a database call DOES need it.
func (b *Bank) Balance(ctx context.Context, id string) (int64, error) {
	// No b.mu here: Get takes the bank's read lock itself. Taking b.mu
	// again here would deadlock, because Go mutexes aren't re-entrant.
	acc, err := b.Get(id)
	if err != nil {
		return 0, fmt.Errorf("balance: %w", err) // keep the chain: errors.Is still finds ErrAccountNotFound
	}

	// The account's own lock: a transfer might be changing this balance right now.
	acc.lock()
	defer acc.unlock()
	return acc.balanceLocked(), nil
}

// Open adds a new account under id. ctx: see Balance.
func (b *Bank) Open(ctx context.Context, id string, acc BankAccount) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if acc == nil {
		return fmt.Errorf("open %s: %w", id, ErrInvalidData)
	}
	if _, exists := b.accounts[id]; exists {
		return fmt.Errorf("open %s: %w", id, ErrAccountExists)
	}
	b.accounts[id] = acc
	return nil
}

func (b *Bank) Get(id string) (BankAccount, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	acc, ok := b.accounts[id]
	if !ok {
		return nil, fmt.Errorf("get %s: %w", id, ErrAccountNotFound)
	}
	return acc, nil
}

func (b *Bank) Close(id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.accounts[id]; !exists {
		return fmt.Errorf("close %s: %w", id, ErrAccountNotFound)
	}
	delete(b.accounts, id)
	return nil
}

// IDs returns every account ID, sorted. (This replaces List: a library
// returns data and lets the caller decide how to print it, which is also
// what makes it testable.)
func (b *Bank) IDs() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return slices.Sorted(maps.Keys(b.accounts))
}

// Transfer moves money between two accounts by ID, ISOLATED: it holds both
// accounts' locks for the whole transfer, so nobody can see the money
// "in flight" between the withdrawal and the deposit.
func (b *Bank) Transfer(ctx context.Context, fromID, toID string, amount int64) error {
	// Same account: locking the same mutex twice would deadlock.
	if fromID == toID {
		return fmt.Errorf("transfer %s -> %s: %w", fromID, toID, ErrSameAccount)
	}

	from, err := b.Get(fromID)
	if err != nil {
		return fmt.Errorf("transfer %s -> %s: %w", fromID, toID, err)
	}
	to, err := b.Get(toID)
	if err != nil {
		return fmt.Errorf("transfer %s -> %s: %w", fromID, toID, err)
	}

	// Slow, cancellable work first, BEFORE taking any lock.
	if b.fraudCheck != nil {
		if err := b.fraudCheck(ctx, fromID, toID, amount); err != nil {
			return fmt.Errorf("transfer %s -> %s: %w", fromID, toID, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("transfer %s -> %s: %w", fromID, toID, err)
	}

	// Lock ordering: always lock the smaller ID first, whatever the direction.
	first, second := from, to
	if toID < fromID {
		first, second = to, from
	}
	first.lock()
	defer first.unlock()
	second.lock()
	defer second.unlock()

	if err := transferLocked(from, to, amount); err != nil {
		return fmt.Errorf("transfer %s -> %s: %w", fromID, toID, err)
	}
	return nil
}

// Total adds up the balances of the given accounts as one consistent
// snapshot: it locks ALL of them (in sorted ID order, like Transfer)
// before reading any balance.
func (b *Bank) Total(ids ...string) (int64, error) {
	ids = slices.Clone(ids)   // don't reorder the caller's slice
	slices.Sort(ids)          // the same lock order as Transfer
	ids = slices.Compact(ids) // the same ID twice would lock it twice

	accounts := make([]BankAccount, 0, len(ids))
	for _, id := range ids {
		acc, err := b.Get(id)
		if err != nil {
			return 0, fmt.Errorf("total: %w", err)
		}
		accounts = append(accounts, acc)
	}

	for _, acc := range accounts {
		acc.lock()
	}
	defer func() {
		for _, acc := range accounts {
			acc.unlock()
		}
	}()

	var total int64
	for _, acc := range accounts {
		total += acc.balanceLocked()
	}
	return total, nil
}
