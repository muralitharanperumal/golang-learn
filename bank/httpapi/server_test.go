// Black-box tests: package httpapi_test only sees what httpapi exports
// (NewServer), exactly like a real client.
package httpapi_test

import (
	"bank"
	"bank/httpapi"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestAPI returns a fresh bank with two known accounts, wrapped in the
// router. Call it once per test (or per table row) so tests can't affect
// each other. The bank is returned too, to check balances after a request.
func newTestAPI(t *testing.T) (http.Handler, *bank.Bank) {
	t.Helper()
	return newTestAPIWithFraud(t, nil) // no fraud check
}

// newTestAPIWithFraud is newTestAPI with a fraud checker (nil = none).
func newTestAPIWithFraud(t *testing.T, fraud bank.FraudChecker) (http.Handler, *bank.Bank) {
	t.Helper()

	b := bank.NewBank(fraud)

	if err := b.Open(context.Background(), "acc-01", &bank.SavingsAccount{
		BaseAccount: bank.BaseAccount{Owner: "Alice", Balance: 100000},
	}); err != nil {
		t.Fatalf("setup: Open(acc-01) error = %v", err)
	}
	if err := b.Open(context.Background(), "acc-02", &bank.CurrentAccount{
		BaseAccount: bank.BaseAccount{Owner: "Bob", Balance: 20000}, // Overdraft 0
	}); err != nil {
		t.Fatalf("setup: Open(acc-02) error = %v", err)
	}

	return httpapi.NewServer(b), b
}

// do sends one request through h (the full router, so routes, methods and
// {id} path values are tested too) and returns the recorded response.
// body may be "" for requests without one.
func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doWithContext(t, h, context.Background(), method, path, body)
}

// doWithContext is do with the request's context set to ctx, to simulate a
// client that disconnects (cancel) or a deadline that runs out.
func doWithContext(t *testing.T, h http.Handler, ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)
	return rec
}

// apiResponse holds any JSON body our API sends. Fields a response doesn't
// have stay at their zero value.
type apiResponse struct {
	ID           string `json:"id"`
	BalanceCents int64  `json:"balance_cents"`
	From         string `json:"from"`
	To           string `json:"to"`
	AmountCents  int64  `json:"amount_cents"`
	Error        string `json:"error"`
}

// decodeJSON checks that rec holds a JSON body and decodes it.
func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) apiResponse {
	t.Helper()

	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want %q", ct, "application/json")
	}
	var got apiResponse
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode response body: %v (body: %q)", err, rec.Body.String())
	}
	return got
}

func TestGetAccount(t *testing.T) {
	// One shared API is fine HERE: GET requests don't change any state, so
	// rows can't affect each other.
	h, _ := newTestAPI(t)

	tests := []struct {
		name         string
		method, path string
		wantStatus   int
		wantJSON     bool   // false for the mux's own plain-text 404/405
		wantBalance  int64  // checked on 200
		wantError    string // checked when not ""
	}{
		{name: "savings account", method: http.MethodGet, path: "/accounts/acc-01",
			wantStatus: http.StatusOK, wantJSON: true, wantBalance: 100000},
		{name: "current account", method: http.MethodGet, path: "/accounts/acc-02",
			wantStatus: http.StatusOK, wantJSON: true, wantBalance: 20000},
		{name: "unknown account", method: http.MethodGet, path: "/accounts/nope",
			wantStatus: http.StatusNotFound, wantJSON: true, wantError: "account not found"},
		// Routing: these never reach our handler; the mux answers them.
		{name: "wrong method", method: http.MethodPost, path: "/accounts/acc-01",
			wantStatus: http.StatusMethodNotAllowed},
		{name: "extra path segment", method: http.MethodGet, path: "/accounts/acc-01/extra",
			wantStatus: http.StatusNotFound},
		{name: "no id", method: http.MethodGet, path: "/accounts/",
			wantStatus: http.StatusNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, tc.method, tc.path, "")

			if rec.Code != tc.wantStatus {
				t.Fatalf("%s %s status = %d, want %d (body: %q)",
					tc.method, tc.path, rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !tc.wantJSON {
				return // the mux's plain-text reply: the status is all we check
			}

			got := decodeJSON(t, rec)
			if tc.wantStatus == http.StatusOK {
				wantID := strings.TrimPrefix(tc.path, "/accounts/")
				if got.ID != wantID || got.BalanceCents != tc.wantBalance {
					t.Errorf("body = {id:%q balance_cents:%d}, want {id:%q balance_cents:%d}",
						got.ID, got.BalanceCents, wantID, tc.wantBalance)
				}
			}
			if got.Error != tc.wantError {
				t.Errorf("error = %q, want %q", got.Error, tc.wantError)
			}
		})
	}
}

func TestTransferAPI(t *testing.T) {
	// Starting balances (newTestAPI): acc-01 savings 100000, acc-02 current 20000, no overdraft.
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantError  string // "" on success
		wantFrom   int64  // acc-01 balance after
		wantTo     int64  // acc-02 balance after
	}{
		// Success
		{name: "success", body: `{"from":"acc-01","to":"acc-02","amount_cents":1500}`,
			wantStatus: http.StatusOK, wantFrom: 98500, wantTo: 21500},
		{name: "exactly the savings limit", body: `{"from":"acc-01","to":"acc-02","amount_cents":50000}`,
			wantStatus: http.StatusOK, wantFrom: 50000, wantTo: 70000},

		// 422: business rules (bank errors)
		{name: "over the savings limit", body: `{"from":"acc-01","to":"acc-02","amount_cents":50001}`,
			wantStatus: http.StatusUnprocessableEntity, wantError: "withdrawal limit exceeded",
			wantFrom: 100000, wantTo: 20000},
		{name: "current has no overdraft", body: `{"from":"acc-02","to":"acc-01","amount_cents":20001}`,
			wantStatus: http.StatusUnprocessableEntity, wantError: "overdraft limit exceeded",
			wantFrom: 100000, wantTo: 20000},

		// 400 / 404: bank errors about the request
		{name: "same account", body: `{"from":"acc-01","to":"acc-01","amount_cents":100}`,
			wantStatus: http.StatusBadRequest, wantError: "cannot transfer to the same account",
			wantFrom: 100000, wantTo: 20000},
		{name: "zero amount", body: `{"from":"acc-01","to":"acc-02","amount_cents":0}`,
			wantStatus: http.StatusBadRequest, wantError: "invalid amount",
			wantFrom: 100000, wantTo: 20000},
		{name: "negative amount", body: `{"from":"acc-01","to":"acc-02","amount_cents":-5}`,
			wantStatus: http.StatusBadRequest, wantError: "invalid amount",
			wantFrom: 100000, wantTo: 20000},
		{name: "unknown receiver", body: `{"from":"acc-01","to":"nope","amount_cents":100}`,
			wantStatus: http.StatusNotFound, wantError: "account not found",
			wantFrom: 100000, wantTo: 20000},

		// 400: readJSON (the body itself is wrong)
		{name: "typo in field name", body: `{"from":"acc-01","to":"acc-02","ammount_cents":1}`,
			wantStatus: http.StatusBadRequest, wantError: `unknown field "ammount_cents"`,
			wantFrom: 100000, wantTo: 20000},
		{name: "amount as a string", body: `{"from":"acc-01","to":"acc-02","amount_cents":"10"}`,
			wantStatus: http.StatusBadRequest, wantError: `field "amount_cents" must be a int64`,
			wantFrom: 100000, wantTo: 20000},
		{name: "broken JSON", body: `{"from":"acc-01",`,
			wantStatus: http.StatusBadRequest, wantError: "request body is not valid JSON",
			wantFrom: 100000, wantTo: 20000},
		{name: "empty body", body: ``,
			wantStatus: http.StatusBadRequest, wantError: "request body is empty",
			wantFrom: 100000, wantTo: 20000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, b := newTestAPI(t) // fresh per row: transfers change state

			rec := do(t, h, http.MethodPost, "/transfers", tc.body)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			got := decodeJSON(t, rec)
			if got.Error != tc.wantError {
				t.Errorf("error = %q, want %q", got.Error, tc.wantError)
			}
			if tc.wantStatus == http.StatusOK && (got.From != "acc-01" || got.To != "acc-02" || got.AmountCents == 0) {
				t.Errorf("success body = %+v, want from acc-01, to acc-02 and the amount", got)
			}

			// The real proof: did the money move (or not)?
			checkBalance(t, b, "acc-01", tc.wantFrom)
			checkBalance(t, b, "acc-02", tc.wantTo)
		})
	}
}

// checkBalance fails the test if account id doesn't hold want cents.
func checkBalance(t *testing.T, b *bank.Bank, id string, want int64) {
	t.Helper()
	got, err := b.Balance(context.Background(), id)
	if err != nil {
		t.Fatalf("Balance(%s) error = %v", id, err)
	}
	if got != want {
		t.Errorf("%s balance = %d, want %d", id, got, want)
	}
}

// TestCreateAccount is a flow, not a table: each step depends on the one
// before it, so all steps share ONE API.
func TestCreateAccount(t *testing.T) {
	h, b := newTestAPI(t)
	body := `{"id":"acc-03","type":"savings","owner":"Carol","initial_cents":5000}`

	// 1. Create → 201 + Location.
	rec := do(t, h, http.MethodPost, "/accounts", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status = %d, want %d (body: %q)", rec.Code, http.StatusCreated, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if loc != "/accounts/acc-03" {
		t.Fatalf("create: Location = %q, want %q", loc, "/accounts/acc-03")
	}
	if got := decodeJSON(t, rec); got.ID != "acc-03" || got.BalanceCents != 5000 {
		t.Errorf("create: body = %+v, want id acc-03 with 5000", got)
	}

	// 2. Follow the Location header → 200: proves it points at the new account.
	rec = do(t, h, http.MethodGet, loc, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status = %d, want %d", loc, rec.Code, http.StatusOK)
	}
	if got := decodeJSON(t, rec); got.BalanceCents != 5000 {
		t.Errorf("GET %s: balance_cents = %d, want 5000", loc, got.BalanceCents)
	}

	// 3. It's a real, usable account: a transfer into it works.
	rec = do(t, h, http.MethodPost, "/transfers", `{"from":"acc-01","to":"acc-03","amount_cents":1000}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("transfer to acc-03: status = %d, want %d (body: %q)", rec.Code, http.StatusOK, rec.Body.String())
	}
	checkBalance(t, b, "acc-03", 6000)

	// 4. Same ID again → 409, and the existing account is untouched.
	rec = do(t, h, http.MethodPost, "/accounts", body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate: status = %d, want %d", rec.Code, http.StatusConflict)
	}
	if got := decodeJSON(t, rec); got.Error != "account already exists" {
		t.Errorf("duplicate: error = %q, want %q", got.Error, "account already exists")
	}
	checkBalance(t, b, "acc-03", 6000) // NOT reset to 5000 by the second POST
}

// TestCreateAccountValidation: every bad input → 400 with its message, and
// no account is created.
func TestCreateAccountValidation(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantError string
	}{
		{"id with a slash", `{"id":"acc/05","type":"savings","owner":"Eve"}`,
			`"id" must be 1-64 characters: letters, digits, "-" or "_"`},
		{"empty id", `{"id":"","type":"savings","owner":"Eve"}`,
			`"id" must be 1-64 characters: letters, digits, "-" or "_"`},
		{"unknown type", `{"id":"acc-05","type":"gold","owner":"Eve"}`,
			`"type" must be "savings" or "current"`},
		{"blank owner", `{"id":"acc-05","type":"savings","owner":"   "}`,
			`"owner" is required`},
		{"negative initial", `{"id":"acc-05","type":"savings","owner":"Eve","initial_cents":-1}`,
			`"initial_cents" must not be negative`},
		{"negative overdraft", `{"id":"acc-05","type":"current","owner":"Eve","overdraft_cents":-1}`,
			`"overdraft_cents" must not be negative`},
		{"overdraft on savings", `{"id":"acc-05","type":"savings","owner":"Eve","overdraft_cents":100}`,
			`"overdraft_cents" is only allowed for current accounts`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, b := newTestAPI(t)

			rec := do(t, h, http.MethodPost, "/accounts", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d (body: %q)", rec.Code, http.StatusBadRequest, rec.Body.String())
			}
			if got := decodeJSON(t, rec); got.Error != tc.wantError {
				t.Errorf("error = %q, want %q", got.Error, tc.wantError)
			}
			// Nothing was created: the bank still has only the two seeded accounts.
			if ids := b.IDs(); len(ids) != 2 {
				t.Errorf("accounts after a rejected create = %v, want only acc-01 and acc-02", ids)
			}
		})
	}
}

// waitForCtx is a fake fraud check that never finishes on its own: it
// returns only when the request's context ends (like blockingFraudCheck in
// the bank tests).
func waitForCtx(ctx context.Context, from, to string, amount int64) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestTransferContextErrors(t *testing.T) {
	body := `{"from":"acc-01","to":"acc-02","amount_cents":1500}`

	tests := []struct {
		name       string
		ctx        func() (context.Context, context.CancelFunc)
		wantStatus int
		wantError  string
	}{
		{
			name: "deadline runs out → 504",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 20*time.Millisecond)
			},
			wantStatus: http.StatusGatewayTimeout, wantError: "request timed out",
		},
		{
			name: "client disconnects → 499",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(20*time.Millisecond, cancel) // the "client" hangs up after 20ms
				return ctx, cancel
			},
			wantStatus: 499, wantError: "request canceled",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, b := newTestAPIWithFraud(t, waitForCtx)
			ctx, cancel := tc.ctx()
			defer cancel()

			rec := doWithContext(t, h, ctx, http.MethodPost, "/transfers", body)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := decodeJSON(t, rec); got.Error != tc.wantError {
				t.Errorf("error = %q, want %q", got.Error, tc.wantError)
			}
			// The fraud check stopped BEFORE any money moved.
			checkBalance(t, b, "acc-01", 100000)
			checkBalance(t, b, "acc-02", 20000)
		})
	}
}

// busyStore is a fake Store: it EMBEDS a real in-memory bank (so Balance
// and Open work as usual) and overrides only Transfer, which always fails
// the way pgstore does after a lock timeout. No database needed.
type busyStore struct {
	*bank.Bank
}

func (busyStore) Transfer(ctx context.Context, fromID, toID string, amount int64) error {
	return fmt.Errorf("transfer %s -> %s: %w: lock timeout (SQLSTATE 55P03)", fromID, toID, bank.ErrBusy)
}

func TestTransferBusy(t *testing.T) {
	h := httpapi.NewServer(busyStore{Bank: bank.NewBank(nil)})
	rec := do(t, h, "POST", "/transfers", `{"from":"acc-01","to":"acc-02","amount_cents":100}`)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want \"1\"", got)
	}
	body := decodeJSON(t, rec)
	if body.Error != bank.ErrBusy.Error() {
		t.Errorf("error = %q, want %q", body.Error, bank.ErrBusy.Error())
	}
	// The internals (SQLSTATE, lock timeout) stay in our logs.
	if strings.Contains(rec.Body.String(), "55P03") {
		t.Errorf("body leaks internal details: %s", rec.Body.String())
	}
}
