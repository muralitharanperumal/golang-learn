// Command demo runs the bank package by hand. The real checks now live
// in the tests (go test -race ./...); this is just to watch it work.
package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"bank"
)

// report handles an error once, in one place: it picks a friendly message.
func report(action string, err error) {
	var fundsErr *bank.InsufficientFundsError
	switch {
	case err == nil:
		fmt.Printf("%s: OK\n", action)
	case errors.As(err, &fundsErr):
		fmt.Printf("%s: FAILED, short by %s\n  detail: %v\n",
			action, bank.FormatCents(fundsErr.Needed-fundsErr.Available), err)
	case errors.Is(err, bank.ErrWithdrawalLimit):
		fmt.Printf("%s: FAILED, savings accounts allow at most 500.00 per withdrawal\n  detail: %v\n", action, err)
	case errors.Is(err, bank.ErrAccountFrozen):
		fmt.Printf("%s: FAILED, the receiving account is frozen; your money was returned\n  detail: %v\n", action, err)
	default:
		fmt.Printf("%s: FAILED\n  detail: %v\n", action, err)
	}
}

func main() {
	ctx := context.Background()
	b := bank.NewBank(bank.RandomDelayCheck(200 * time.Millisecond))

	alice := &bank.SavingsAccount{BaseAccount: bank.BaseAccount{Owner: "Alice", Balance: 100000}}
	bob := &bank.CurrentAccount{BaseAccount: bank.BaseAccount{Owner: "Bob", Balance: 10000}, Overdraft: 20000}
	frozen := &bank.SavingsAccount{BaseAccount: bank.BaseAccount{Owner: "Frozen", Frozen: true}}

	report("open acc-01", b.Open(ctx, "acc-01", alice))
	report("open acc-02", b.Open(ctx, "acc-02", bob))
	report("open acc-03", b.Open(ctx, "acc-03", frozen))

	report("alice -> bob 600.00", b.Transfer(ctx, "acc-01", "acc-02", 60000))
	report("alice -> bob 300.00", b.Transfer(ctx, "acc-01", "acc-02", 30000))
	report("alice -> frozen 100.00", b.Transfer(ctx, "acc-01", "acc-03", 10000))
	report("alice -> unknown", b.Transfer(ctx, "acc-01", "acc-99", 100))

	for _, id := range b.IDs() {
		acc, _ := b.Get(id) // the IDs come from the bank itself, so Get can't fail here
		fmt.Println(id, acc.Describe())
	}

	fmt.Println("Alice's statement:")
	for _, tx := range alice.Statement(10) {
		fmt.Printf("  %-10s %10s\n", tx.Kind, bank.FormatCents(tx.Amount))
	}

	// Concurrent transfers in both directions, each with its own timeout.
	prem := &bank.SavingsAccount{BaseAccount: bank.BaseAccount{Owner: "Prem", Balance: 100000}}
	arun := &bank.SavingsAccount{BaseAccount: bank.BaseAccount{Owner: "Arun", Balance: 100000}}
	report("open acc-05", b.Open(ctx, "acc-05", prem))
	report("open acc-06", b.Open(ctx, "acc-06", arun))

	var wg sync.WaitGroup
	results := make(chan error, 200)
	for range 100 {
		for _, dir := range [][2]string{{"acc-05", "acc-06"}, {"acc-06", "acc-05"}} {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
				results <- b.Transfer(ctx, dir[0], dir[1], 100)
			})
		}
	}
	wg.Wait()
	close(results)

	done, timedOut := 0, 0
	for err := range results {
		switch {
		case err == nil:
			done++
		case errors.Is(err, context.DeadlineExceeded):
			timedOut++
		default:
			report("concurrent transfer", err)
		}
	}
	total, err := b.Total("acc-05", "acc-06")
	if err != nil {
		report("total", err)
		return
	}
	fmt.Printf("concurrent: %d done, %d timed out, total %s (must be 2000.00)\n",
		done, timedOut, bank.FormatCents(total))
}
