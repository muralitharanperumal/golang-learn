package httpapi

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
)

// statusRecorder wraps an http.ResponseWriter to remember the status code,
// because http.ResponseWriter has no way to read it back.
//
// Embedding promotes Header() and Write() unchanged; we override only
// WriteHeader (the Lesson 3 promoted-method idea, used on purpose this time).
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	// Only the FIRST call counts: net/http ignores later ones (and logs
	// "superfluous WriteHeader"), so we must ignore them too, or the log
	// would show a status the client never got.
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap gives http.ResponseController access to the original writer, so
// features like Flush still work through our wrapper.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// LogRequests is middleware: it wraps next and logs one structured line per
// request, after the request has finished.
func LogRequests(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// Default 200: a handler that only calls Write never calls
		// WriteHeader, and net/http sends 200 for it.
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r) // run the real handler, with our wrapper as its writer

		// Pick a level from the status: 5xx is our problem, 4xx the client's.
		level := slog.LevelInfo
		switch {
		case rec.status >= 500:
			level = slog.LevelError
		case rec.status >= 400:
			level = slog.LevelWarn
		}

		// Never log request bodies: they hold account IDs and amounts.
		logger.LogAttrs(r.Context(), level, "request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
			slog.String("remote", r.RemoteAddr),
		)
	})
}

// Recover is middleware that turns a panic in next into a logged 500 JSON
// response, instead of a dropped connection. Put it INSIDE LogRequests, so
// the request log sees the 500.
func Recover(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A deferred function runs even while a panic unwinds the stack;
		// recover() inside it stops the panic and returns its value.
		defer func() {
			v := recover()
			if v == nil {
				return // no panic: the normal path
			}
			// http.ErrAbortHandler is net/http's own "abort this response
			// quietly" panic: not a bug, so let net/http handle it.
			if v == http.ErrAbortHandler {
				panic(v)
			}

			logger.LogAttrs(r.Context(), slog.LevelError, "panic",
				slog.Any("error", v),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("stack", string(debug.Stack())), // where it happened
			)
			// Caveat: if the handler had already written its status before
			// panicking, this can't change it (net/http keeps the first one).
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal error"})
		}()

		next.ServeHTTP(w, r)
	})
}
