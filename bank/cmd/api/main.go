// Command api runs the bank as an HTTP JSON API on $PORT (default 8080).
//
// With DATABASE_URL set, accounts live in Postgres; without it, in memory
// (seeded with two accounts, gone when the process stops).
package main

import (
	"bank"
	"bank/httpapi"
	"bank/pgstore"
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	// Structured JSON logs to stdout (Kubernetes collects stdout).
	// SetDefault also sends the plain log.Printf calls below through it,
	// so every line the program writes is JSON.
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	// Optional slow fraud check, e.g. FRAUD_MAX_DELAY=3s (unset = no check).
	var fraud bank.FraudChecker
	if v := os.Getenv("FRAUD_MAX_DELAY"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			log.Fatalf("FRAUD_MAX_DELAY=%q: %v", v, err)
		}
		fraud = bank.RandomDelayCheck(d)
		log.Printf("fraud check enabled: up to %v per transfer", d)
	}
	// Pick the store. Everything after this line only sees httpapi.Store.
	var store httpapi.Store
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		connectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		db, err := pgstore.Connect(connectCtx, dsn)
		cancel()
		if err != nil {
			// Never log the DSN itself: it contains the password.
			log.Fatalf("database: %v", err)
		}
		defer db.Close() // runs after the graceful shutdown below: requests finish first
		store = pgstore.New(db, fraud)
		log.Printf("store: postgres")
	} else {
		store = newMemoryStore(fraud)
		log.Printf("store: in memory (set DATABASE_URL to use Postgres)")
	}

	// Config from the environment (12-factor style; Docker/k8s set env vars).
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	// An explicit http.Server: http.ListenAndServe has NO timeouts, so slow
	// or malicious clients could hold connections open forever.
	srv := &http.Server{
		Addr: ":" + port,
		// The router, wrapped in middleware (outermost first):
		// LogRequests → Recover → router. Recover sits INSIDE the logger,
		// so a panic becomes a 500 that the request log still records.
		Handler: httpapi.LogRequests(logger, httpapi.Recover(logger, httpapi.NewServer(store))),

		// Headers must arrive within 5s: the Slowloris fix.
		ReadHeaderTimeout: 5 * time.Second,
		// The whole request (headers + body). Our bodies are at most 1 MiB.
		ReadTimeout: 10 * time.Second,
		// End of the request headers → end of the response. Must be longer
		// than the slowest handler (e.g. a slow fraud check), or good
		// responses get cut off.
		WriteTimeout: 30 * time.Second,
		// How long a keep-alive connection may wait for its next request.
		IdleTimeout: 60 * time.Second,
	}

	// 1. A context that is canceled on Ctrl+C (SIGINT) or SIGTERM (what
	//    Kubernetes, Docker and systemd send to stop a process).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 2. Run the server in its own goroutine: ListenAndServe blocks, and
	//    main must stay free to wait for the signal.
	go func() {
		log.Printf("listening on %s", srv.Addr)
		err := srv.ListenAndServe()
		// 3. After Shutdown, ListenAndServe returns ErrServerClosed: that's
		//    the normal way it ends, not a failure. Anything else (e.g. the
		//    port is in use) means we can't run at all.
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()

	// 4. Wait here until a signal arrives.
	<-ctx.Done()
	stop() // restore default signal handling: a SECOND Ctrl+C now kills at once
	log.Println("shutting down: waiting for in-flight requests (max 10s)")

	// 5. Graceful shutdown: stop accepting new connections, close idle ones,
	//    and wait for active requests to finish, for up to 10s. Use a NEW
	//    context: ctx is already canceled, so Shutdown(ctx) wouldn't wait at all.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// The 10s ran out: some requests were still running. Close them hard.
		log.Printf("graceful shutdown timed out: %v; closing connections", err)
		srv.Close()
	}
	log.Println("stopped")
}

// newMemoryStore is an in-memory bank with two seed accounts: it starts
// empty every run, unlike the database.
func newMemoryStore(fraud bank.FraudChecker) *bank.Bank {
	b := bank.NewBank(fraud)
	alice := &bank.SavingsAccount{BaseAccount: bank.BaseAccount{Owner: "Alice", Balance: 100000}}
	bob := &bank.CurrentAccount{BaseAccount: bank.BaseAccount{Owner: "Bob", Balance: 20000}, Overdraft: 10000}
	for id, acc := range map[string]bank.BankAccount{"acc-01": alice, "acc-02": bob} {
		if err := b.Open(context.Background(), id, acc); err != nil {
			log.Fatalf("seed %s: %v", id, err) // can't start without them: exit
		}
	}
	return b
}

// Compile-time checks: the build fails right here if either store stops
// satisfying httpapi.Store (e.g. someone changes a method's signature).
var (
	_ httpapi.Store = (*bank.Bank)(nil)
	_ httpapi.Store = (*pgstore.Store)(nil)
)
