package peer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

// errRedirect refuses a redirect. The daemon never sends one, so following it
// could only carry the token somewhere it was not checked for.
var errRedirect = errors.New("the daemon answered with a redirect, which it never sends; not followed")

// Client returns an HTTP client for this plugin's own daemon. It connects to
// loopback only, sends nothing until the kernel confirms the listener belongs
// to the user running this process, ignores proxy settings and never follows
// a redirect.
func Client(timeout time.Duration) *http.Client {
	return client(timeout, Self())
}

func client(timeout time.Duration, allowed ...uint32) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			// Loopback is exempt from the proxy variables already; saying so
			// keeps a later edit from routing the token through one.
			Proxy:           nil,
			DialContext:     dialer(allowed...),
			MaxIdleConns:    2,
			IdleConnTimeout: 30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
	}
}

// dialer connects only to loopback and hands the connection back only once
// its server side is confirmed to belong to one of allowed.
func dialer(allowed ...uint32) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if err := RequireLoopback(addr); err != nil {
			return nil, fmt.Errorf("%w; the daemon listens on this machine only", err)
		}
		var d net.Dialer
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if err := Check(conn, allowed...); err != nil {
			conn.Close()
			return nil, fmt.Errorf("%w; the token was not sent", err)
		}
		return conn, nil
	}
}

// Reason strips net/http's method-and-URL wrapper from an error, so a refusal
// reads as its own sentence; anything else comes back unchanged.
func Reason(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
