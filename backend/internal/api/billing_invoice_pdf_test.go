//go:build !community

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The invoice PDF endpoint answers with BYTES, never a redirect.
//
// 🔴 It used to 302 a cached invoice to a presigned SOS URL, and downloading an
// invoice returned 401 for nine days (05-09 → 14-09-2026). Neither half of that
// redirect can work from the app's browser: the `pulse-invoices` bucket has no
// CORS configuration, so a cross-origin fetch following the redirect cannot read
// the body; and the client's fallback — a top-level navigation to the endpoint —
// carries no Authorization header, because the credential has been an in-memory
// Bearer since the per-app-sessions migration.
//
// These pin the contract the frontend now relies on: 200, application/pdf, the
// bytes, and a Content-Disposition the browser can actually read.

func serve(t *testing.T, number *string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/pdf", func(c *gin.Context) { servePDF(c, number, body) })
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/pdf", nil))
	return w
}

func TestServePDF_AnswersBytesNotARedirect(t *testing.T) {
	n := "VF/2026/00030"
	w := serve(t, &n, []byte("%PDF-1.4 fake"))

	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d — a 3xx here is the bug this test exists for", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Errorf("Content-Type: want application/pdf, got %q", ct)
	}
	if w.Header().Get("Location") != "" {
		t.Errorf("Location header set (%q) — the endpoint must not redirect", w.Header().Get("Location"))
	}
	if got := w.Body.String(); got != "%PDF-1.4 fake" {
		t.Errorf("body: want the PDF bytes, got %q", got)
	}
}

func TestServePDF_NamesTheFileAfterTheInvoice(t *testing.T) {
	n := "VF/2026/00030"
	w := serve(t, &n, []byte("x"))

	// Slashes are not filename-safe, and every invoice number has two of them.
	want := `attachment; filename="VF-2026-00030.pdf"`
	if got := w.Header().Get("Content-Disposition"); got != want {
		t.Errorf("Content-Disposition: want %q, got %q", want, got)
	}
	// Without this the browser hides the header from the app's own JavaScript,
	// because the API is a different origin from the app.
	if got := w.Header().Get("Access-Control-Expose-Headers"); got != "Content-Disposition" {
		t.Errorf("Access-Control-Expose-Headers: want Content-Disposition, got %q", got)
	}
}

func TestServePDF_FallsBackWhenTheInvoiceHasNoNumber(t *testing.T) {
	// InvoiceNumber is a *string on the mirror and a draft may carry none —
	// a nil deref here would 500 a download that was otherwise fine.
	for _, number := range []*string{nil, strPtr("")} {
		w := serve(t, number, []byte("x"))
		if w.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d", w.Code)
		}
		want := `attachment; filename="invoice.pdf"`
		if got := w.Header().Get("Content-Disposition"); got != want {
			t.Errorf("Content-Disposition: want %q, got %q", want, got)
		}
	}
}
