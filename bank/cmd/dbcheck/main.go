// Command dbcheck connects to the bank's Postgres and reads accounts: a
// first database/sql program.
//
//	go run ./cmd/dbcheck            show acc-01, then list all accounts
//	go run ./cmd/dbcheck acc-02     show acc-02 instead
package main

import (
	"bank"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	// The blank import (_) runs the package's init(), which registers the
	// "pgx" driver with database/sql. We never call pgx directly.
	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	// Config from the environment, like PORT in cmd/api. The default is the
	// LIMITED app user, never the superuser. Local dev password only.
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://bank_app:bank_app@localhost:5434/bank"
	}

	// sql.Open does NOT connect: it only checks the arguments and creates
	// the (empty) pool. One *sql.DB for the whole program, shared by all
	// goroutines.
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		log.Fatalf("open: %v", err)
	}
	defer db.Close() // closes every connection in the pool when main returns

	// Pool limits: the defaults are unlimited open connections and only 2 idle.
	db.SetMaxOpenConns(10)                  // at most 10 connections (= 10 Postgres processes)
	db.SetMaxIdleConns(10)                  // keep them for reuse instead of closing them
	db.SetConnMaxLifetime(30 * time.Minute) // recycle now and then (DB restarts, failovers)

	// Every database call gets a context: 5s for this whole program.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// PingContext really connects (and logs in): the first moment a wrong
	// password or a stopped database shows up.
	if err := db.PingContext(ctx); err != nil {
		log.Fatalf("ping: %v", err)
	}
	fmt.Println("connected")

	id := "acc-01"
	if len(os.Args) > 1 {
		id = os.Args[1]
	}
	showAccount(ctx, db, id)
	listAccounts(ctx, db)

	s := db.Stats()
	fmt.Printf("pool: open=%d in-use=%d idle=%d\n", s.OpenConnections, s.InUse, s.Idle)
}

// showAccount reads ONE row: QueryRowContext + Scan.
func showAccount(ctx context.Context, db *sql.DB, id string) {
	var owner string
	var balance int64

	// $1 is a placeholder: id is sent SEPARATELY from the SQL text, so it
	// can never be run as SQL (no SQL injection).
	err := db.QueryRowContext(ctx,
		`SELECT owner, balance_cents FROM accounts WHERE id = $1`, id,
	).Scan(&owner, &balance) // copy the columns, in order, into our variables

	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Not a failure: the query worked, it just found nothing.
		fmt.Printf("%s: no such account\n", id)
	case err != nil:
		log.Fatalf("query %s: %v", id, err)
	default:
		fmt.Printf("%s: %s has %s\n", id, owner, bank.FormatCents(balance))
	}
}

// listAccounts reads MANY rows: QueryContext + rows.Next + Scan.
func listAccounts(ctx context.Context, db *sql.DB) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, kind, owner, balance_cents, frozen FROM accounts ORDER BY id`)
	if err != nil {
		log.Fatalf("list: %v", err)
	}
	// ⚠️ Without Close, this connection is never returned to the pool.
	defer rows.Close()

	fmt.Println("all accounts:")
	for rows.Next() { // moves to the next row; false when there are no more (or on error)
		var id, kind, owner string
		var balance int64
		var frozen bool
		if err := rows.Scan(&id, &kind, &owner, &balance, &frozen); err != nil {
			log.Fatalf("scan: %v", err)
		}
		fmt.Printf("  %-7s %-8s %-6s %10s  frozen=%v\n", id, kind, owner, bank.FormatCents(balance), frozen)
	}
	// rows.Next returns false on errors too (e.g. the connection dropped
	// mid-way): rows.Err tells the two apart.
	if err := rows.Err(); err != nil {
		log.Fatalf("list rows: %v", err)
	}
}
