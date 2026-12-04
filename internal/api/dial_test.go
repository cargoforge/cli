package api

import (
	"context"
	"errors"
	"net"
	"strings"
	"syscall"
	"testing"
)

// unreachableV6 is the error Go's dialer returned on a host with no IPv6
// route, for an API address that has an AAAA record first.
func unreachableV6() error {
	return &net.OpError{
		Op: "dial", Net: "tcp",
		Addr: &net.TCPAddr{IP: net.ParseIP("2a06:98c1:3121::5"), Port: 443},
		Err:  &net.OpError{Op: "connect", Err: syscall.ENETUNREACH},
	}
}

type fakeDial struct {
	networks []string
	results  map[string]error // per network; a nil error connects
}

func (f *fakeDial) dial(_ context.Context, network, _ string) (net.Conn, error) {
	f.networks = append(f.networks, network)
	if err := f.results[network]; err != nil {
		return nil, err
	}
	c, _ := net.Pipe()
	return c, nil
}

func TestRetriesOverIPv4WhenIPv6Fails(t *testing.T) {
	f := &fakeDial{results: map[string]error{"tcp": unreachableV6()}}
	conn, err := retryIPv4(f.dial)(context.Background(), "tcp", "api.cargoforge.dev:443")
	if err != nil {
		t.Fatalf("want an IPv4 connection, got %v", err)
	}
	conn.Close()
	if strings.Join(f.networks, ",") != "tcp,tcp4" {
		t.Fatalf("dialed %v, want tcp then tcp4", f.networks)
	}
}

func TestSaysWhenThereIsNoIPv4Address(t *testing.T) {
	noA := &net.OpError{Op: "dial", Net: "tcp4", Err: &net.AddrError{Err: "no suitable address found", Addr: "api.cargoforge.dev"}}
	f := &fakeDial{results: map[string]error{"tcp": unreachableV6(), "tcp4": noA}}
	_, err := retryIPv4(f.dial)(context.Background(), "tcp", "api.cargoforge.dev:443")
	if err == nil || !strings.Contains(err.Error(), "no IPv4 address") {
		t.Fatalf("got %v, want it to say there's no IPv4 address", err)
	}
	if !errors.Is(err, syscall.ENETUNREACH) {
		t.Fatalf("%v should still wrap the IPv6 error", err)
	}
}

func TestReportsBothErrors(t *testing.T) {
	v4 := &net.OpError{Op: "dial", Net: "tcp4", Addr: &net.TCPAddr{IP: net.ParseIP("104.21.0.1"), Port: 443}, Err: syscall.ECONNREFUSED}
	f := &fakeDial{results: map[string]error{"tcp": unreachableV6(), "tcp4": v4}}
	_, err := retryIPv4(f.dial)(context.Background(), "tcp", "api.cargoforge.dev:443")
	if err == nil || !strings.Contains(err.Error(), "2a06:98c1:3121::5") || !strings.Contains(err.Error(), "over IPv4: ") {
		t.Fatalf("got %v, want both the IPv6 and IPv4 errors", err)
	}
}

func TestNoRetryWhenIPv4Failed(t *testing.T) {
	v4 := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}, Err: syscall.ECONNREFUSED}
	f := &fakeDial{results: map[string]error{"tcp": v4}}
	if _, err := retryIPv4(f.dial)(context.Background(), "tcp", "localhost:1"); err != v4 {
		t.Fatalf("got %v, want the original error", err)
	}
	if len(f.networks) != 1 {
		t.Fatalf("dialed %v, want no retry", f.networks)
	}
}

// The CLI's transport still dials an ordinary IPv4 address.
func TestTransportUsesRetryingDialer(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			c.Close()
		}
	}()
	conn, err := newTransport().DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}
