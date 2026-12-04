package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Transport is what every CLI request goes through: Go's default transport
// with a dialer that retries over IPv4 when the dual-stack dial fails on an
// IPv6 address.
//
// Go's dialer already races IPv6 and IPv4 (Happy Eyeballs), and starts IPv4
// at once when IPv6 fails fast ("network is unreachable"). But when both
// fail it returns only the first family's error, so a host with a broken
// IPv6 route sees "dial tcp [2a06:…]:443: connect: network is unreachable"
// and never learns whether IPv4 was tried, failed too, or had no address.
// The retry here makes one more IPv4 attempt on its own and, if that fails,
// reports both errors.
var Transport http.RoundTripper = newTransport()

func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = retryIPv4(d.DialContext)
	return t
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// retryIPv4 wraps dial: when a "tcp" dial fails on an IPv6 address, it
// dials again with "tcp4".
func retryIPv4(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err == nil || network != "tcp" || ctx.Err() != nil || !failedOnIPv6(err) {
			return conn, err
		}
		conn, err4 := dial(ctx, "tcp4", addr)
		if err4 == nil {
			return conn, nil
		}
		return nil, &dualStackError{v6: err, v4: err4}
	}
}

// failedOnIPv6 reports whether err is a dial error for an IPv6 address.
func failedOnIPv6(err error) bool {
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		return false
	}
	tcp, ok := opErr.Addr.(*net.TCPAddr)
	return ok && tcp.IP.To4() == nil && tcp.IP.To16() != nil
}

// dualStackError is an IPv6 dial failure followed by a failed IPv4 retry.
type dualStackError struct {
	v6, v4 error
}

func (e *dualStackError) Error() string {
	var addrErr *net.AddrError
	if errors.As(e.v4, &addrErr) {
		// "no suitable address": DNS has no A record for the host.
		return fmt.Sprintf("%v (and the host has no IPv4 address to try)", e.v6)
	}
	return fmt.Sprintf("%v; over IPv4: %v", e.v6, e.v4)
}

func (e *dualStackError) Unwrap() []error { return []error{e.v6, e.v4} }
