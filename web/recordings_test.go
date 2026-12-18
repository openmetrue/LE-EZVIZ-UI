package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSaveRejectsNonPost(t *testing.T) {
	rec := httptest.NewRecorder()
	handleSave(rec, httptest.NewRequest(http.MethodGet, "/save", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status=%d", rec.Code)
	}
}

func TestSaveInactiveReturns503(t *testing.T) {
	orig := streamer
	streamer = NewStreamer() // never started: not running, not starting
	t.Cleanup(func() { streamer = orig })
	rec := httptest.NewRecorder()
	handleSave(rec, httptest.NewRequest(http.MethodPost, "/save", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503 while the stream is inactive", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type=%q", ct)
	}
}

func TestSaveEmptyRingReturns503(t *testing.T) {
	orig := streamer
	streamer = &Streamer{running: true}
	t.Cleanup(func() {
		streamer = orig
		rawRingClear()
	})
	rawRingClear()
	rec := httptest.NewRecorder()
	handleSave(rec, httptest.NewRequest(http.MethodPost, "/save", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503 with an empty ring", rec.Code)
	}
}
