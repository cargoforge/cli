package api

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The CLI's HTTPS to the API carries tokens and `env set` values, so it must
// offer post-quantum key exchange (docs/post-quantum-inventory.md). Go
// offers X25519MLKEM768 by default from Go 1.24, but only when go.mod says
// go 1.24 or later: an older go line sets GODEBUG tlsmlkem=0.
func TestTheClientOffersPostQuantumKeyExchange(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	srv.TLS = &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, // nothing classical
	}
	srv.StartTLS()
	defer srv.Close()

	c := New(srv.URL, "")
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	// Trust the test certificate; curves are left at Go's defaults, as in
	// the real client.
	c.HTTP.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}

	if err := c.Get(context.Background(), "/health", nil); err != nil {
		t.Fatalf("handshake with an ML-KEM-only server failed: %v", err)
	}
}
