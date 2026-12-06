package handler

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"testing"

	"github.com/borg001/ipfs-filestorage/internal/config"
	"github.com/borg001/ipfs-filestorage/internal/middleware"
)

// The attachments of a partner's application (theGHub1/docs#308): the API
// uploads spreadsheets with its key, and a user's session still cannot.
func TestHandleUpload_ServiceExtensionsOnlyWithAPIKey(t *testing.T) {
	cfg := &config.Config{
		Upload: config.UploadConfig{
			MaxFileSize:       1024,
			AllowedExtensions: []string{"pdf", "txt"},
			AllowedMimeTypes:  map[string]bool{"application/pdf": true, "text/plain; charset=utf-8": true},
			ServiceExtensions: config.DefaultServiceUploadExtensions,
		},
		Pinning: config.PinningConfig{RetryDelayMs: 100, Retries: 1},
	}
	h := setupTestHandler(cfg)
	upload := func(name, contentType string, apiKey bool) int {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", `form-data; name="file"; filename="`+name+`"`)
		header.Set("Content-Type", contentType)
		part, _ := writer.CreatePart(header)
		part.Write([]byte("name,amount\nA,1\n"))
		writer.Close()
		req := httptest.NewRequest(http.MethodPost, "/upload", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		if apiKey {
			req = req.WithContext(middleware.ContextWithAPIKey(req.Context()))
		}
		w := httptest.NewRecorder()
		h.HandleUpload(w, req)
		return w.Code
	}
	xlsx := "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	if code := upload("report.csv", "text/csv", true); code != http.StatusOK {
		t.Fatalf("csv with the API key: %d", code)
	}
	if code := upload("report.xlsx", xlsx, true); code != http.StatusOK {
		t.Fatalf("xlsx with the API key: %d", code)
	}
	for _, file := range [][2]string{{"report.csv", "text/csv"}, {"report.xlsx", xlsx}} {
		if code := upload(file[0], file[1], false); code != http.StatusBadRequest {
			t.Fatalf("%s from a session: %d", file[0], code)
		}
	}
	// The key does not open other types either.
	if code := upload("page.html", "text/html", true); code != http.StatusBadRequest {
		t.Fatalf("html with the API key: %d", code)
	}
	if code := upload("report.csv", "text/html", true); code != http.StatusBadRequest {
		t.Fatalf("csv sent as html with the API key: %d", code)
	}
}
