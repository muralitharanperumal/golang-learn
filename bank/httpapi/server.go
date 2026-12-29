// Package httpapi exposes a bank over HTTP as a JSON REST API.
package httpapi

import (
	"bank"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Store is what the handlers need from a bank: exactly these three
// methods, nothing more. It's defined HERE, by the code that uses it
// ("accept interfaces"), not in package bank or pgstore. Both
// *bank.Bank (in memory) and *pgstore.Store (Postgres) satisfy it
// without knowing this interface exists: Go interfaces are implicit.
//
// Errors must be the bank's sentinels (bank.ErrAccountNotFound, ...), so
// writeError can map them to statuses whatever the store is.
type Store interface {
	Balance(ctx context.Context, id string) (int64, error)
	Open(ctx context.Context, id string, acc bank.BankAccount) error
	Transfer(ctx context.Context, fromID, toID string, amount int64) error
}

// Server holds what the handlers need. Each request runs in its own
// goroutine, so the store must be safe for concurrent use (both are:
// Bank has its own locks, and *sql.DB is a concurrency-safe pool).
type Server struct {
	store Store
}

// NewServer builds the router and returns it as an http.Handler.
func NewServer(store Store) http.Handler {
	s := &Server{store: store}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /accounts/{id}", s.handleGetAccount)
	mux.HandleFunc("POST /transfers", s.handleTransfer)
	mux.HandleFunc("POST /accounts", s.handleCreateAccount)
	return mux
}

// --- response types (exported fields + json tags = what clients see) ---

type accountResponse struct {
	ID           string `json:"id"`
	BalanceCents int64  `json:"balance_cents"` // money as integer cents, never float
}

type errorResponse struct {
	Error string `json:"error"`
}

// transferRequest is the JSON body of POST /transfers.
type transferRequest struct {
	From        string `json:"from"`
	To          string `json:"to"`
	AmountCents int64  `json:"amount_cents"`
}

type transferResponse struct {
	From        string `json:"from"`
	To          string `json:"to"`
	AmountCents int64  `json:"amount_cents"`
}

// --- handlers ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id") // the {id} part of the pattern

	balance, err := s.store.Balance(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return // without this, the code below would ALSO run and write a second response
	}

	writeJSON(w, http.StatusOK, accountResponse{ID: id, BalanceCents: balance})
}

func (s *Server) handleTransfer(w http.ResponseWriter, r *http.Request) {
	var req transferRequest
	if err := readJSON(w, r, &req); err != nil {
		writeError(w, err) // a *requestError: 400 or 413
		return
	}

	// No checks here for amount <= 0, same account or unknown IDs: Transfer
	// already does them, and writeError maps its errors. The rules live in
	// ONE place (package bank), not copied into every API.
	//
	// r.Context() is canceled if the client disconnects, so a slow fraud
	// check stops instead of running for nobody. On top of that, give the
	// transfer its OWN deadline, shorter than the server's WriteTimeout
	// (30s): the work stops cleanly with a 504, instead of finishing after
	// the response can no longer be written (the WriteTimeout trap).
	ctx, cancel := context.WithTimeout(r.Context(), transferTimeout)
	defer cancel()

	if err := s.store.Transfer(ctx, req.From, req.To, req.AmountCents); err != nil {
		writeError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, transferResponse{From: req.From, To: req.To, AmountCents: req.AmountCents})
}

// createAccountRequest is the JSON body of POST /accounts.
type createAccountRequest struct {
	ID             string `json:"id"`
	Type           string `json:"type"` // "savings" or "current"
	Owner          string `json:"owner"`
	InitialCents   int64  `json:"initial_cents"`
	OverdraftCents int64  `json:"overdraft_cents"` // current accounts only
}

// validID: IDs end up in URLs (/accounts/{id}), so allow only URL-safe
// characters. A "/" in an ID would make the account unreachable by GET.
var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var req createAccountRequest
	if err := readJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}

	// Input validation: is the request well-formed? (Business rules stay
	// in package bank; this only checks the shape of what the client sent.)
	if msg := validateCreateAccount(req); msg != "" {
		writeError(w, &requestError{http.StatusBadRequest, msg})
		return
	}

	// Map the API's "type" string to a Go type. Build BaseAccount inside each
	// literal: assigning a shared `base` variable would COPY its sync.Mutex
	// (go vet: copylocks).
	var acc bank.BankAccount
	switch req.Type {
	case "savings":
		acc = &bank.SavingsAccount{
			BaseAccount: bank.BaseAccount{Owner: req.Owner, Balance: req.InitialCents},
		}
	case "current":
		acc = &bank.CurrentAccount{
			BaseAccount: bank.BaseAccount{Owner: req.Owner, Balance: req.InitialCents},
			Overdraft:   req.OverdraftCents,
		}
	}

	if err := s.store.Open(r.Context(), req.ID, acc); err != nil {
		writeError(w, err) // ErrAccountExists → 409
		return
	}

	// 201 Created + where to find the new resource. Set headers BEFORE
	// writeJSON, which sends the status line.
	w.Header().Set("Location", "/accounts/"+req.ID)
	writeJSON(w, http.StatusCreated, accountResponse{ID: req.ID, BalanceCents: req.InitialCents})
}

// validateCreateAccount returns a message for the client, or "" if req is OK.
func validateCreateAccount(req createAccountRequest) string {
	switch {
	case !validID.MatchString(req.ID):
		return `"id" must be 1-64 characters: letters, digits, "-" or "_"`
	case req.Type != "savings" && req.Type != "current":
		return `"type" must be "savings" or "current"`
	case strings.TrimSpace(req.Owner) == "":
		return `"owner" is required`
	case req.InitialCents < 0:
		return `"initial_cents" must not be negative`
	case req.OverdraftCents < 0:
		return `"overdraft_cents" must not be negative`
	case req.Type == "savings" && req.OverdraftCents != 0:
		return `"overdraft_cents" is only allowed for current accounts`
	}
	return ""
}

// --- helpers ---

// writeJSON writes v as a JSON response with the given status code.
// Order matters: headers, then status, then body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json") // 1. headers
	w.WriteHeader(status)                              // 2. status (only once!)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// The status is already sent, so we can't change it to 500 now;
		// the best we can do is log it (usually the client hung up).
		log.Printf("write json response: %v", err)
	}
}

// errorStatuses maps each known bank error to its HTTP status: the one
// place where domain errors become HTTP. The first match wins, so put more
// specific errors first if one ever wraps another.
var errorStatuses = []struct {
	err    error
	status int
}{
	// 400: the request itself is wrong
	{bank.ErrInvalidAmount, http.StatusBadRequest},
	{bank.ErrSameAccount, http.StatusBadRequest},
	{bank.ErrInvalidData, http.StatusBadRequest},
	// 404: no such resource
	{bank.ErrAccountNotFound, http.StatusNotFound},
	// 409: clashes with the current state
	{bank.ErrAccountExists, http.StatusConflict},
	// 422: a valid request that a business rule refuses
	{bank.ErrInsufficientFunds, http.StatusUnprocessableEntity}, // also matches *InsufficientFundsError, thanks to Unwrap
	{bank.ErrWithdrawalLimit, http.StatusUnprocessableEntity},
	{bank.ErrOverdraftLimit, http.StatusUnprocessableEntity},
	{bank.ErrAccountFrozen, http.StatusUnprocessableEntity},
	// 503: temporarily unable; nothing happened, safe to retry later
	{bank.ErrBusy, http.StatusServiceUnavailable},
}

const (
	// transferTimeout bounds one transfer (mostly the fraud check). It must
	// stay well below the server's WriteTimeout (30s in cmd/api).
	transferTimeout = 10 * time.Second

	// statusClientClosedRequest is nginx's non-standard 499: "the client
	// closed the connection before the server answered". net/http has no
	// constant for it, but log tools widely understand it.
	statusClientClosedRequest = 499
)

// requestError is a problem with the HTTP request itself (bad JSON, too
// big...). We wrote its message ourselves, so it's safe to send to the client.
type requestError struct {
	status int
	msg    string
}

func (e *requestError) Error() string { return e.msg }

// maxBodyBytes caps request bodies: without a limit, a client could send
// gigabytes and exhaust our memory.
const maxBodyBytes = 1 << 20 // 1 MiB

// readJSON decodes the request body (exactly one JSON object) into dst,
// which must be a pointer. Its errors are *requestError, for writeError.
func readJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields() // a typo like "ammount_cents" → error, not a silent 0

	if err := dec.Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.As(err, &tooBig):
			return &requestError{http.StatusRequestEntityTooLarge,
				fmt.Sprintf("request body must be at most %d bytes", tooBig.Limit)}
		case errors.Is(err, io.EOF):
			return &requestError{http.StatusBadRequest, "request body is empty"}
		case errors.As(err, &syntaxErr), errors.Is(err, io.ErrUnexpectedEOF):
			return &requestError{http.StatusBadRequest, "request body is not valid JSON"}
		case errors.As(err, &typeErr):
			return &requestError{http.StatusBadRequest,
				fmt.Sprintf("field %q must be a %s", typeErr.Field, typeErr.Type)}
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			// encoding/json has no error type for this one, so we match its text.
			return &requestError{http.StatusBadRequest, strings.TrimPrefix(err.Error(), "json: ")}
		default:
			return &requestError{http.StatusBadRequest, "invalid request body"}
		}
	}

	// Exactly ONE object: `{"a":1}{"b":2}` would otherwise be half-read.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return &requestError{http.StatusBadRequest, "request body must contain a single JSON object"}
	}
	return nil
}

// writeError turns err into a JSON error response.
func writeError(w http.ResponseWriter, err error) {
	// Problems with the request: our own messages, safe to send as they are.
	var reqErr *requestError
	if errors.As(err, &reqErr) {
		writeJSON(w, reqErr.status, errorResponse{Error: reqErr.msg})
		return
	}

	// Context errors: not bugs, so not "internal error" + 500.
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		// Our deadline ran out while waiting on something slow (e.g. the
		// fraud check, an "upstream" service): 504 Gateway Timeout.
		writeJSON(w, http.StatusGatewayTimeout, errorResponse{Error: "request timed out"})
		return
	case errors.Is(err, context.Canceled):
		// The client disconnected (or the server is force-closing its
		// connection): nobody will read this response. We still write a
		// status, so the request log records 499 instead of a false 200.
		writeJSON(w, statusClientClosedRequest, errorResponse{Error: "request canceled"})
		return
	}

	for _, e := range errorStatuses {
		if errors.Is(err, e.err) {
			// Send the sentinel's short message, NOT err.Error(): the full
			// chain can include internal details such as another
			// customer's name ("transfer to Bob (rolled back): ...").
			if e.status == http.StatusServiceUnavailable {
				// Tells clients (and proxies) how long to wait before
				// retrying: 1 second. Must be set before writeJSON
				// writes the status line (headers, then status, then body).
				w.Header().Set("Retry-After", "1")
			}
			writeJSON(w, e.status, errorResponse{Error: e.err.Error()})
			return
		}
	}

	// Unknown error = our bug. Full detail goes to OUR logs, not to the client.
	log.Printf("internal error: %v", err)
	writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal error"})
}
