package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRootToPortal(t *testing.T) {
	rec := httptest.NewRecorder()
	rootToPortal(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/portal/" {
		t.Errorf("/ -> %d %q, want 302 to /portal/", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	rootToPortal(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/nope -> %d, want 404", rec.Code)
	}
}
