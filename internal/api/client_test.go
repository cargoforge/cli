package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// refused: a server that answers every request 401 with body.
func refused(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestARefusedKeySaysToLogInByDefault(t *testing.T) {
	for body, want := range map[string]string{
		``: "not signed in, or the sign-in expired: run `cargoforge login`",
		`{"detail":"Could not validate credentials."}`: "Could not validate credentials. (run `cargoforge login`)",
	} {
		c := New(refused(t, body).URL, "k")
		if err := c.Get(context.Background(), "/projects", nil); err == nil || err.Error() != want {
			t.Errorf("%q: got %v, want %q", body, err, want)
		}
	}
}

func TestARefusedKeySaysTheClientsHintInstead(t *testing.T) {
	for body, want := range map[string]string{
		``: "the API answered 401 Unauthorized (check the CI trusts)",
		`{"detail":{"message":"That token has expired.","code":"expired"}}`: "That token has expired. (check the CI trusts)",
		`{"detail":"No good: check the CI trusts"}`:                         "No good: check the CI trusts",
	} {
		c := New(refused(t, body).URL, "k")
		c.LoginHint = "check the CI trusts"
		err := c.Get(context.Background(), "/projects", nil)
		if err == nil || err.Error() != want || strings.Contains(err.Error(), "login") {
			t.Errorf("%q: got %v, want %q", body, err, want)
		}
	}
}
