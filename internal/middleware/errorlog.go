package middleware

import (
	"context"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

type failureNoteKey struct{}

type failureNote struct {
	mu     sync.Mutex
	reason string
}

// NoteFailure records why a request is about to be answered with an error.
// ServerErrorLog prints it on the line of a 5xx answer. The reason must not
// carry credentials: no tokens, grants or Authorization values.
func NoteFailure(r *http.Request, reason string) {
	if r == nil {
		return
	}
	if note, ok := r.Context().Value(failureNoteKey{}).(*failureNote); ok {
		note.mu.Lock()
		note.reason = reason
		note.mu.Unlock()
	}
}

// ServerErrorLog writes one line for every answer of 500 and above: status,
// method, path without the query (grants and tokens travel there), time
// taken and the cause a handler noted with NoteFailure. A 503 under load was
// answered without a word in the log, and its cause had to be guessed.
func ServerErrorLog() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started := time.Now()
			note := &failureNote{}
			r = r.WithContext(context.WithValue(r.Context(), failureNoteKey{}, note))
			recorder := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(recorder, r)
			if recorder.status < http.StatusInternalServerError {
				return
			}
			note.mu.Lock()
			reason := note.reason
			note.mu.Unlock()
			if reason == "" {
				reason = "no cause noted"
			}
			log.Printf("[HTTP] %d %s %s after %s: %s", recorder.status, r.Method, r.URL.Path,
				time.Since(started).Round(time.Millisecond), reason)
		})
	}
}

// statusRecorder keeps the status a handler wrote and passes the rest
// through, including Flush (HLS, video) and ReadFrom (sendfile for files).
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(status int) {
	if s.status == 0 {
		s.status = status
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	if from, ok := s.ResponseWriter.(io.ReaderFrom); ok {
		return from.ReadFrom(src)
	}
	return io.Copy(s.ResponseWriter, src)
}

func (s *statusRecorder) Flush() {
	if flusher, ok := s.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection's own writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}
