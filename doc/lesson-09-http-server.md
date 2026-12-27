# Lesson 9: HTTP server and httptest: learnings and decisions

The bank (`bank/`) exposed as a JSON REST API with `net/http`, tested with
`net/http/httptest`, and made production-ready (timeouts, graceful shutdown,
logging, panic recovery).

Code: `bank/httpapi/` (server, middleware, tests) and `bank/cmd/api/` (main).

---

## 1. Structure and layout

| Decision | Why |
|---|---|
| `bank/` (domain) → `bank/httpapi/` (HTTP) → `bank/cmd/api/` (main) | `bank` knows nothing about HTTP, so a gRPC server (Lesson 10) can reuse it without changes |
| **Thin handlers**: decode → call the bank → respond | Business rules (limits, same account, amount ≤ 0) live **once**, in `bank`. Handlers don't repeat them |
| Added a public `Bank.Balance(id)` | Other packages can't call lowercase `lock()` or `balanceLocked()`. Package boundaries are enforced |
| Only `NewServer` and the middleware are exported | `writeJSON`, `readJSON` and the handlers are internal. Export only what other packages need |

**Bug avoided:** `Balance` taking `b.mu.Lock()` and then calling `Get`, which
takes the same lock → **deadlock**. Go mutexes aren't re-entrant.

## 2. Routing and responses

- **Go 1.22 `ServeMux` patterns**: `"GET /accounts/{id}"` with
  `r.PathValue("id")`. You get **405** for a wrong method and **404** for an
  unknown path for free, with no framework needed.
- Patterns are **case-sensitive**: `"Get /..."` silently returns 405 for every
  real request.
- **Every request runs in its own goroutine**, so all shared state (the `Bank`)
  must be safe for concurrent use. That's where Lessons 6–7 pay off.
- **Response order:** headers → `WriteHeader` → body. Headers set after the
  status are silently dropped, and the status can only be set once.
- **`return` after every error response**, or the handler writes a second
  response.
- **Money as integer cents** (`balance_cents`), never floats.
- **JSON tags** keep the API contract (`balance_cents`) separate from Go field
  names. Only exported fields are encoded. `json:"-"` keeps secrets out.

## 3. Requests and errors

**`readJSON`**, three traps and their fixes:

| Trap | Fix |
|---|---|
| A huge body uses up memory | `http.MaxBytesReader`, 1 MiB → **413** (exactly 1 MiB is allowed) |
| A typo field (`ammount_cents`) silently becomes 0 | `DisallowUnknownFields()` → **400** |
| `{"a":1}{"b":2}` gets half-read | a second `Decode` must return `io.EOF` |

**One place maps errors to statuses** (`writeError`), checked in this order:

1. `*requestError` (our own messages) → 400 / 413
2. context errors → **504** (`DeadlineExceeded`) / **499** (`Canceled`)
3. the `errorStatuses` table → 400 bad input, 404 not found, **409** exists,
   **422** business rule refused
4. anything else → **500 `"internal error"`**, with the details logged

**Key decisions:**

- **Clients get the short sentinel message, never the wrapped chain.** The
  chain can leak another customer's name (`"transfer to Bob (rolled back)..."`).
- **4xx = the client must change something** (don't retry). **5xx = our side**
  (a retry might help).
- `switch err { case errors.Is(...) }` doesn't compile, and
  `switch err { case ErrX: }` uses `==`, which breaks with wrapping. **Use a
  tagless `switch` or a loop with `errors.Is`.**
- **Validate input at the edge** (required fields, enums, ID format); **enforce
  business rules in the domain**.
- IDs are restricted by a regexp (`^[A-Za-z0-9_-]{1,64}$`), because an ID with
  `/` would be created but unreachable by `GET`.
- **201 + `Location`** for creates. Set the header before writing the status.
- `go vet` (copylocks) caught that copying a `BaseAccount` copies its mutex.
  Build it inside each literal.

## 4. Testing with httptest

- **Black-box tests** (`package httpapi_test`) use only exported names, like a
  real client.
- **Test through the router** (`NewServer(b).ServeHTTP`), not the handler
  functions. Otherwise `PathValue` is empty and route bugs go unnoticed.
- `httptest.NewRequest` / `NewRequestWithContext` + `NewRecorder`: no network,
  fast.
- **Decode the JSON and compare fields**, not raw strings.
- **A fresh API per row when requests change state.** A shared API is fine only
  for read-only tests.
- **Check side effects** (balances after every request, failed ones included),
  not just status codes.
- **Prove each test by breaking the code on purpose:** a test that can't fail
  is worthless.
- **Error messages are part of the API contract**, so tests check them exactly.
- `go test -cover` is per package, so `Bank.Balance` tested only through httpapi
  doesn't count for `bank`. Use `-coverpkg=./...` to count every package.

## 5. Production basics

### Server timeouts

Zero means "wait forever", and that's what `http.ListenAndServe` gives you.

| Setting | Stops | Note |
|---|---|---|
| `ReadHeaderTimeout` 5s | Slowloris | the minimum every server needs |
| `ReadTimeout` 10s | slow bodies | `MaxBytesReader` limits **size**, this limits **time** |
| `WriteTimeout` 30s | stuck handlers / slow readers | ⚠️ **doesn't stop the handler**: the work can complete while the client gets EOF |
| `IdleTimeout` 60s | dead keep-alive connections | defaults to `ReadTimeout` if left unset |

**Bound the work with a context deadline shorter than `WriteTimeout`** (a 10s
`transferTimeout`), so slow work stops cleanly with a 504 before any money
moves.

### Graceful shutdown

- `signal.NotifyContext` (SIGINT + **SIGTERM**, which Kubernetes sends) turns a
  signal into a context.
- The server runs in a goroutine. `ErrServerClosed` is the **normal** ending;
  anything else (port in use) → exit 1.
- `stop()` only resets **signal handling**, so a second Ctrl+C kills at once.
  It doesn't touch connections.
- `Shutdown` (with a **new** 10s context, because `ctx` is already canceled)
  stops accepting, closes idle connections and **waits**. It **doesn't cancel**
  in-flight requests.
- If time runs out: `srv.Close()` → connections are cut → their `r.Context()`
  is canceled → ctx-aware work stops.
- **Money stays safe** because the cancellable fraud check runs **before**
  money moves (the Lesson 7 design), not because of `Shutdown`.
- The 10s limit stays below Kubernetes' 30s grace period.

```
time (s)     0    1    2    3    4    5    6    7    8    9    10   11   12
             |    |    |    |    |    |    |    |    |    |    |    |    |
Ctrl+C            v SIGINT
listener     open # CLOSED: new connections refused
main         ─────+ Shutdown waits (max 10s) ·······················+ Close() -> exit

Client A     [══ fraud 3s ══] money moves -> 200 OK
Client B        [═════════════════ fraud 9s ═════════════════] money moves -> 200 OK
Client C     [══════════ fraud 15s (would need until 15s) ══════════X cut: NO money, empty reply
Client D     idle─X closed at 1s (no request running: harmless)
Client E               X connect -> refused (listener closed)
```

### Middleware (`func(http.Handler) http.Handler`)

- `statusRecorder` **embeds** `ResponseWriter` and overrides only `WriteHeader`.
  That's Lesson 3's promoted-method idea, used on purpose. Pass `rec` (not `w`)
  to `next`, or the log silently says 200 for everything.
- It defaults to 200, records only the first `WriteHeader`, and has `Unwrap()`
  for `ResponseController`.
- **`slog` JSON logs to stdout**, with the level chosen from the status (5xx
  ERROR, 4xx WARN). **Never log bodies.**
- `Recover`: `defer` + `recover()` → a 500 JSON response + an ERROR log with
  `debug.Stack()`. Re-panic for `http.ErrAbortHandler`.
- **Order: `LogRequests(Recover(router))`.** The logger only sees what returns
  to it; swapped, a panic skips the log line.
- ⚠️ `recover` only works in the **same goroutine**. A panic in a goroutine
  started by a handler crashes the whole server.

## 6. Open problem carried to Lesson 9b

**Idempotency.** EOF, a 504 or a dropped connection all mean "the client
doesn't know whether the transfer happened". A retry can move money **twice**.
Fix: **idempotency keys** backed by the database.
