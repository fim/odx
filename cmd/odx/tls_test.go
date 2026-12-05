package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTLSInfoServesTheCAAndThePort(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), []byte("-----BEGIN CERTIFICATE-----\nx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })
	h := withTLSInfo(next, dir, ":7342")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/odx-ca.pem", nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/x-x509-ca-cert" || !strings.Contains(rec.Header().Get("Content-Disposition"), "odx-ca.pem") {
		t.Fatalf("ca: %d %v", rec.Code, rec.Header())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/tls", nil))
	var info struct {
		Enabled bool
		Port    string
		CA      string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil || !info.Enabled || info.Port != "7342" || info.CA != "/odx-ca.pem" {
		t.Fatalf("info %s %v", rec.Body, err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/state", nil))
	if rec.Code != 299 {
		t.Fatal("other paths must reach the gateway")
	}
	// Disabled: no CA, enabled false.
	off := withTLSInfo(next, dir, "")
	rec = httptest.NewRecorder()
	off.ServeHTTP(rec, httptest.NewRequest("GET", "/odx-ca.pem", nil))
	if rec.Code != 404 {
		t.Fatalf("disabled ca: %d", rec.Code)
	}
}
