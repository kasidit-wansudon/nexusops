package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealth(t *testing.T) {
	w := httptest.NewRecorder()
	handleHealth(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "healthy") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}

func TestCreateAndListItems(t *testing.T) {
	w := httptest.NewRecorder()
	handleCreateItem(w, httptest.NewRequest(http.MethodPost, "/api/items", strings.NewReader(`{"name":"lamp"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: got %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	handleListItems(w, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if !strings.Contains(w.Body.String(), "lamp") {
		t.Errorf("the new item is not listed: %s", w.Body)
	}
}
