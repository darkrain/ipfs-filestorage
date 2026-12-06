package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateCIDTakesNothingAfterTheCID(t *testing.T) {
	good := "QmTaUGmo3MkNcRHsphuj5D9zuEfdRTUVX6GmyXbsQdygkT"
	if err := validateCID(good); err != nil {
		t.Fatalf("a real CID was refused: %v", err)
	}
	for _, bad := range []string{good + "/original", good + "/../x", good[:40] + "/orig", "Qm" + "000000000000000000000000000000000000000000.o", "bafy..", ""} {
		if validateCID(bad) == nil {
			t.Fatalf("%q passed as a CID", bad)
		}
	}
}

func TestStoredFilesNeverRunAsPages(t *testing.T) {
	for contentType, inline := range map[string]bool{
		"image/jpeg": true, "video/mp4": true, "image/webp": true,
		"text/html": false, "image/svg+xml": false, "application/pdf": false, "text/html; charset=utf-8": false,
	} {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", contentType)
		setUserFileHeaders(w, contentType)
		if w.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("%s: no CSP", contentType)
		}
		if got := w.Header().Get("Content-Disposition") == ""; got != inline {
			t.Fatalf("%s: inline=%v, want %v", contentType, got, inline)
		}
	}
}

func TestADownloadKeepsItsUploadedName(t *testing.T) {
	for name, want := range map[string]string{
		"case.pdf":              `attachment; filename=case.pdf`,
		"../../etc/passwd":      `attachment; filename=passwd`,
		"отчёт.xlsx":            `attachment; filename*=utf-8''%D0%BE%D1%82%D1%87%D1%91%D1%82.xlsx`,
		"a\"b\r\nX-Evil: 1.csv": `attachment; filename="abX-Evil: 1.csv"`,
		"":                      `attachment`,
	} {
		w := httptest.NewRecorder()
		setUserFileHeaders(w, "application/pdf")
		nameDownload(w, name)
		if got := w.Header().Get("Content-Disposition"); got != want {
			t.Fatalf("%q: %q, want %q", name, got, want)
		}
	}
	w := httptest.NewRecorder()
	setUserFileHeaders(w, "image/png")
	nameDownload(w, "photo.png")
	if got := w.Header().Get("Content-Disposition"); got != "" {
		t.Fatalf("a picture opens in place, got %q", got)
	}
	w = httptest.NewRecorder()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	setUserFileHeaders(w, "text/plain; charset=utf-8")
	nameDownload(w, "traffic.csv")
	if got := w.Header().Get("Content-Disposition"); got != `attachment; filename=traffic.csv` {
		t.Fatalf("a named csv opened in place: %q", got)
	}
	w = httptest.NewRecorder()
	w.Header().Set("Content-Type", "text/plain")
	setUserFileHeaders(w, "text/plain")
	nameDownload(w, "")
	if got := w.Header().Get("Content-Disposition"); got != "" {
		t.Fatalf("an unnamed text file changed: %q", got)
	}
}

func TestDeletingAFileNeedsTheServerKey(t *testing.T) {
	h := &Handler{}
	w := httptest.NewRecorder()
	h.HandleDelete(w, httptest.NewRequest(http.MethodDelete, "/file/QmTaUGmo3MkNcRHsphuj5D9zuEfdRTUVX6GmyXbsQdygkT", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("a signed-in session deleted a file: %d", w.Code)
	}
}
