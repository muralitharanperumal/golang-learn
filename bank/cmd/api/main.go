// Command api runs the bank as an HTTP JSON API on $PORT (default 8080).
package main

import (
	"bank"
	"bank/httpapi"
	"log"
	"net/http"
	"os"
)

func main() {
	b := bank.NewBank(nil) // no fraud check for now

	// Seed accounts (an in-memory bank starts empty every run; a database comes in Lesson 9b).
	alice := &bank.SavingsAccount{BaseAccount: bank.BaseAccount{Owner: "Alice", Balance: 100000}}
	bob := &bank.CurrentAccount{BaseAccount: bank.BaseAccount{Owner: "Bob", Balance: 20000}, Overdraft: 10000}
	for id, acc := range map[string]bank.BankAccount{"acc-01": alice, "acc-02": bob} {
		if err := b.Open(id, acc); err != nil {
			log.Fatalf("seed %s: %v", id, err) // can't start without them: exit
		}
	}

	// Config from the environment (12-factor style; Docker/k8s set env vars).
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	addr := ":" + port
	log.Printf("listening on %s", addr)
	// ListenAndServe only returns on failure (e.g. the port is in use), so
	// whatever it returns is fatal.
	log.Fatal(http.ListenAndServe(addr, httpapi.NewServer(b)))
}
