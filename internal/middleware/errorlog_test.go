package middleware

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestServerErrorLogWritesCauseWithoutQuery(t *testing.T) {
	buf := captureLog(t)
	h := ServerErrorLog()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		NoteFailure(r, "media policy: context deadline exceeded")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/file/QmA/100x100?grant=secret&token=secret", nil))
	line := buf.String()
	if !strings.Contains(line, "[HTTP] 503 GET /file/QmA/100x100 after ") || !strings.Contains(line, ": media policy: context deadline exceeded") {
		t.Fatalf("line %q", line)
	}
	if strings.Contains(line, "secret") {
		t.Fatalf("query leaked into the log: %q", line)
	}
}

func TestServerErrorLogQuietBelow500AndWithoutCause(t *testing.T) {
	buf := captureLog(t)
	for _, status := range []int{200, 403, 404, 429} {
		ServerErrorLog()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			NoteFailure(r, "not printed")
			w.WriteHeader(status)
		})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	}
	if buf.Len() != 0 {
		t.Fatalf("logged %q", buf.String())
	}
	ServerErrorLog()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	if !strings.Contains(buf.String(), "[HTTP] 502 GET /x after ") || !strings.Contains(buf.String(), "no cause noted") {
		t.Fatalf("line %q", buf.String())
	}
}

func TestServerErrorLogKeepsWriterAbilities(t *testing.T) {
	var flushed, readFrom bool
	ServerErrorLog()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, readFrom = w.(io.ReaderFrom)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
			flushed = true
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	if !flushed {
		t.Fatal("Flush is lost")
	}
	if !readFrom {
		t.Fatal("ReadFrom is lost")
	}
}
