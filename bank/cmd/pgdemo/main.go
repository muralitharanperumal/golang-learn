// Command pgdemo tries pgstore against the Docker database: it opens two
// accounts, loads them back, and shows the business rules running on a
// loaded account.
//
//	go run ./cmd/pgdemo
package main

import (
	"bank"
	"bank/pgstore"
	"context"
	"fmt"
	"log"
	"os"
	"time"
)

func main() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://bank_app:bank_app@localhost:5434/bank"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, err := pgstore.Connect(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	store := pgstore.New(db, nil)

	// 1. Open: Go value -> INSERT. The Go type decides the kind column.
	dave := &bank.SavingsAccount{BaseAccount: bank.BaseAccount{Owner: "Dave", Balance: 2500}}
	erin := &bank.CurrentAccount{BaseAccount: bank.BaseAccount{Owner: "Erin"}, Overdraft: 5000}
	for id, acc := range map[string]bank.BankAccount{"demo-01": dave, "demo-02": erin} {
		if err := store.Open(ctx, id, acc); err != nil {
			log.Fatal(err)
		}
		fmt.Println("opened", id)
	}

	// 2. Get: SELECT -> Go value. The kind column decides the Go type.
	for _, id := range []string{"demo-01", "demo-02", "acc-03"} {
		acc, err := store.Get(ctx, id)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("get %s: %T  %s\n", id, acc, acc.Describe())
	}

	// 3. The rules run in Go, on the loaded value...
	acc, err := store.Get(ctx, "demo-02")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("withdraw 40.00 from Erin (overdraft 50.00):", acc.Withdraw(4000))
	fmt.Println("withdraw 20.00 more:                     ", acc.Withdraw(2000))
	fmt.Println("in Go:", acc.Describe())

	// ...but nothing was saved: the database still has the old balance.
	balance, err := store.Balance(ctx, "demo-02")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("in the database:", bank.FormatCents(balance))
}
