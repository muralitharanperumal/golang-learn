package httpapi_test

import (
	"bank/httpapi"
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// logLine is one JSON line written by LogRequests.
type logLine struct {
	Level  string  `json:"level"`
	Msg    string  `json:"msg"`
	Method string  `json:"method"`
	Path   string  `json:"path"`
	Status int     `json:"status"`
	Ms     float64 `json:"duration_ms"`
}

// captureLogs returns a logger that writes JSON into buf, so a test can
// read back exactly what was logged.
func captureLogs(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, nil))
}

func TestLogRequests(t *testing.T) {
	api, _ := newTestAPI(t)

	tests := []struct {
		name       string
		handler    http.Handler
		method     string
		path       string
		wantStatus int
		wantLevel  string
	}{
		{"ok", api, http.MethodGet, "/accounts/acc-01", 200, "INFO"},
		{"handler error", api, http.MethodGet, "/accounts/nope", 404, "WARN"},
		{"mux 405", api, http.MethodDelete, "/healthz", 405, "WARN"},

		// Handlers written just for this test, to hit the recorder's edge cases:
		{"only Write, no WriteHeader → 200",
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("hi"))
			}), http.MethodGet, "/x", 200, "INFO"},
		{"second WriteHeader is ignored",
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				w.WriteHeader(http.StatusOK) // too late: the client already got 500
			}), http.MethodGet, "/x", 500, "ERROR"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			h := httpapi.LogRequests(captureLogs(&buf), tc.handler)

			rec := do(t, h, tc.method, tc.path, "")

			// The client got the status...
			if rec.Code != tc.wantStatus {
				t.Fatalf("response status = %d, want %d", rec.Code, tc.wantStatus)
			}
			// ...and the log line says the SAME status.
			var got logLine
			if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
				t.Fatalf("log is not one JSON line: %v (log: %q)", err, buf.String())
			}
			if got.Msg != "request" || got.Method != tc.method || got.Path != tc.path {
				t.Errorf("log = %+v, want msg request, %s %s", got, tc.method, tc.path)
			}
			if got.Status != tc.wantStatus {
				t.Errorf("logged status = %d, want %d", got.Status, tc.wantStatus)
			}
			if got.Level != tc.wantLevel {
				t.Errorf("logged level = %q, want %q", got.Level, tc.wantLevel)
			}
			if got.Ms < 0 {
				t.Errorf("duration_ms = %v, want >= 0", got.Ms)
			}
		})
	}
}

// panicky is a handler with a bug: a nil map write panics.
var panicky = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	var m map[string]int
	m["boom"] = 1 // panic: assignment to entry in nil map
})

// readLogLines splits buf into its JSON lines.
func readLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	dec := json.NewDecoder(buf)
	for dec.More() {
		var line map[string]any
		if err := dec.Decode(&line); err != nil {
			t.Fatalf("bad log line: %v", err)
		}
		lines = append(lines, line)
	}
	return lines
}

func TestRecover(t *testing.T) {
	var buf bytes.Buffer
	logger := captureLogs(&buf)
	h := httpapi.LogRequests(logger, httpapi.Recover(logger, panicky)) // the order main uses

	rec := do(t, h, http.MethodGet, "/boom", "") // must NOT crash the test

	// The client gets a proper 500 JSON error, not a dropped connection.
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if got := decodeJSON(t, rec); got.Error != "internal error" {
		t.Errorf("error = %q, want %q", got.Error, "internal error")
	}

	// Two log lines: Recover's "panic" (with the stack), then LogRequests' "request".
	lines := readLogLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want 2: %v", len(lines), lines)
	}
	p, req := lines[0], lines[1]
	if p["msg"] != "panic" || p["level"] != "ERROR" {
		t.Errorf("first line = %v, want an ERROR panic line", p)
	}
	if !strings.Contains(fmt.Sprint(p["error"]), "nil map") {
		t.Errorf("panic error = %v, want the panic message", p["error"])
	}
	if !strings.Contains(fmt.Sprint(p["stack"]), "middleware_test.go") {
		t.Errorf("stack does not point at the panicking code")
	}
	if req["msg"] != "request" || req["status"] != float64(500) || req["level"] != "ERROR" {
		t.Errorf("request line = %v, want status 500 at ERROR", req)
	}
}

// TestRecoverWrongOrder shows why Recover must sit INSIDE LogRequests.
func TestRecoverWrongOrder(t *testing.T) {
	var buf bytes.Buffer
	logger := captureLogs(&buf)
	h := httpapi.Recover(logger, httpapi.LogRequests(logger, panicky)) // swapped

	rec := do(t, h, http.MethodGet, "/boom", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	// The panic skips the code after next.ServeHTTP in LogRequests, so the
	// "request" line is never written: only Recover's "panic" line exists.
	lines := readLogLines(t, &buf)
	for _, l := range lines {
		if l["msg"] == "request" {
			t.Fatalf("unexpected request line in the wrong order: %v", l)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("got %d log lines, want only the panic line", len(lines))
	}
}
