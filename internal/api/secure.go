package api

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// CheckURL refuses an API address the token would cross the network in the
// clear to: it must be https://, or http:// to this machine (localhost,
// 127.0.0.0/8, ::1) for a local control plane.
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q isn't a URL like https://api.cargoforge.dev", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return nil
	case "http", "ws":
		if isLoopback(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("refusing %s: plain http would send your token unencrypted; use https://", raw)
	}
	return fmt.Errorf("%q: the API address must start with https://", raw)
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkRedirect is the CLI's http.Client CheckRedirect: Go's own limit of
// 10, and never a redirect from https to plain http, which would send the
// request (and, on the same host, its Authorization header) in the clear.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return CheckURL(req.URL.String())
}
