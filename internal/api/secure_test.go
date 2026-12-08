package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckURL(t *testing.T) {
	for _, ok := range []string{
		"https://api.cargoforge.dev", "http://localhost:18000", "http://127.0.0.1:8000",
		"http://[::1]:8000", "wss://api.cargoforge.dev/x",
	} {
		if err := CheckURL(ok); err != nil {
			t.Errorf("CheckURL(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{
		"http://api.cargoforge.dev", "http://10.0.0.5:8000", "ftp://api.cargoforge.dev",
		"api.cargoforge.dev", "ws://example.com",
	} {
		if err := CheckURL(bad); err == nil {
			t.Errorf("CheckURL(%q) = nil, want an error", bad)
		}
	}
}

func TestATokenIsNeverSentOverPlainHTTPToAnotherMachine(t *testing.T) {
	c := New("http://api.example.com", "secret-token")
	err := c.Get(context.Background(), "/projects", nil)
	if err == nil || !strings.Contains(err.Error(), "unencrypted") {
		t.Fatalf("Get over http = %v, want a refusal", err)
	}
}

func TestARedirectToPlainHTTPIsRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://api.example.com/projects", http.StatusFound)
	}))
	defer srv.Close()
	c := New(srv.URL, "secret-token")
	c.HTTP.Transport = srv.Client().Transport
	err := c.Get(context.Background(), "/projects", nil)
	if err == nil || !strings.Contains(err.Error(), "unencrypted") {
		t.Fatalf("redirect to http = %v, want a refusal", err)
	}
}
