package peer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// format writes an address the way the kernel's tables do, so fixtures hold on
// any byte order.
func format(ip net.IP, width, port int) string {
	b := ip.To16()
	if width == net.IPv4len {
		b = ip.To4()
	}
	var sb strings.Builder
	for i := 0; i < len(b); i += 4 {
		fmt.Fprintf(&sb, "%08X", binary.NativeEndian.Uint32(b[i:]))
	}
	return fmt.Sprintf("%s:%04X", sb.String(), port)
}

func row(slot int, local, remote, state string, uid int) string {
	return fmt.Sprintf("%4d: %s %s %s 00000000:00000000 00:00000000 00000000 %5d        0 %d 1 0000000000000000 20 4 30 10 -1",
		slot, local, remote, state, uid, 40000+slot)
}

const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"

func TestParseAddr(t *testing.T) {
	cases := []struct {
		ip    string
		width int
	}{
		{"127.0.0.1", net.IPv4len},
		{"127.0.0.53", net.IPv4len},
		{"::1", net.IPv6len},
		{"::ffff:127.0.0.1", net.IPv6len},
		{"fe80::1:2:3:4", net.IPv6len},
	}
	for _, c := range cases {
		want := net.ParseIP(c.ip)
		ip, port, err := parseAddr(format(want, c.width, 8098))
		if err != nil {
			t.Fatalf("%s: %v", c.ip, err)
		}
		if !ip.Equal(want) || port != 8098 {
			t.Errorf("%s: got %s:%d", c.ip, ip, port)
		}
	}
	// The literal form on a little-endian machine, as seen in /proc/net/tcp.
	if binary.NativeEndian.Uint16([]byte{1, 0}) == 1 {
		ip, port, err := parseAddr("0100007F:1F9A")
		if err != nil || !ip.Equal(net.IPv4(127, 0, 0, 1)) || port != 8090 {
			t.Errorf("literal: got %s:%d, %v", ip, port, err)
		}
	}
	for _, bad := range []string{"", "0100007F", "XYZ:1F9A", "01007F:1F9A", "0100007F:XYZ"} {
		if _, _, err := parseAddr(bad); err == nil {
			t.Errorf("%q: parsed", bad)
		}
	}
}

func TestScanPicksServerSide(t *testing.T) {
	lo := net.IPv4(127, 0, 0, 1)
	server := &net.TCPAddr{IP: lo, Port: 8098}
	client := &net.TCPAddr{IP: lo, Port: 51234}
	s4 := format(lo, net.IPv4len, server.Port)
	c4 := format(lo, net.IPv4len, client.Port)

	table := strings.Join([]string{
		header,
		row(0, s4, format(net.IPv4zero, net.IPv4len, 0), "0A", 0), // the listener
		row(1, c4, s4, stateEstablished, 1000),                    // the client's view
		row(2, s4, c4, "06", 0),                                   // a stale TIME_WAIT
		row(3, s4, c4, stateEstablished, 1234),                    // the server's view
	}, "\n")
	uid, found, err := scan(strings.NewReader(table), server, client)
	if err != nil || !found || uid != 1234 {
		t.Fatalf("got uid %d found %v err %v, want the server side's 1234", uid, found, err)
	}

	// Without the server's entry nothing is claimed, least of all the
	// TIME_WAIT row's uid 0.
	table = strings.Join([]string{header, row(1, c4, s4, stateEstablished, 1000),
		row(2, s4, c4, "06", 0)}, "\n")
	if _, found, _ := scan(strings.NewReader(table), server, client); found {
		t.Fatal("found an owner without a live server entry")
	}

	// A dual-stack listener lists the connection under v4-mapped addresses.
	mapped := strings.Join([]string{header, row(0,
		format(lo, net.IPv6len, server.Port), format(lo, net.IPv6len, client.Port),
		stateSynRecv, 0)}, "\n")
	if uid, found, err := scan(strings.NewReader(mapped), server, client); err != nil || !found || uid != 0 {
		t.Fatalf("mapped: got uid %d found %v err %v", uid, found, err)
	}
}

// dial connects to a real listener and keeps accepting until the test ends.
func dial(t *testing.T, listenNet, listenAddr, dialNet string, dialHost string) net.Conn {
	t.Helper()
	ln, err := net.Listen(listenNet, listenAddr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", listenAddr, err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	conn, err := net.DialTimeout(dialNet, net.JoinHostPort(dialHost, fmt.Sprint(port)), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestOwnerOfRealConnections(t *testing.T) {
	cases := []struct{ name, listenNet, listenAddr, dialNet, dialHost string }{
		{"ipv4", "tcp4", "127.0.0.1:0", "tcp4", "127.0.0.1"},
		{"ipv6", "tcp6", "[::1]:0", "tcp6", "::1"},
		{"dual-stack", "tcp", "[::]:0", "tcp4", "127.0.0.1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conn := dial(t, c.listenNet, c.listenAddr, c.dialNet, c.dialHost)
			uid, err := Owner(conn)
			if err != nil {
				t.Fatal(err)
			}
			if uid != Self() {
				t.Fatalf("owner %d, want this process's %d", uid, Self())
			}
			if err := Check(conn, Self()); err != nil {
				t.Fatal(err)
			}
			err = Check(conn, Self()+1)
			if !errors.Is(err, ErrForeignOwner) || !Refused(err) {
				t.Fatalf("a listener of uid %d passed a check for %d: %v", Self(), Self()+1, err)
			}
		})
	}
}

type fakeConn struct {
	net.Conn
	local, remote net.Addr
}

func (f fakeConn) LocalAddr() net.Addr  { return f.local }
func (f fakeConn) RemoteAddr() net.Addr { return f.remote }

func TestOwnerRefusesOffMachine(t *testing.T) {
	conn := fakeConn{
		local:  &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 50000},
		remote: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 8098},
	}
	if _, err := Owner(conn); !errors.Is(err, ErrNotLoopback) {
		t.Fatalf("got %v", err)
	}
}

func TestRequireLoopback(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8098", "127.1.2.3:1", "[::1]:8098", "localhost:8098", "LOCALHOST:1"} {
		if err := RequireLoopback(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:8098", "[::]:8098", "192.0.2.1:8098", "example.com:80",
		"localhost.example.com:1", ":8098", "127.0.0.1"} {
		if err := RequireLoopback(bad); !errors.Is(err, ErrNotLoopback) {
			t.Errorf("%s: got %v", bad, err)
		}
	}
}

// server answers every request and counts them, and whether a token came.
func server(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var hits, tokens atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" {
			tokens.Add(1)
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits, &tokens
}

func get(c *http.Client, url string) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func TestClientSendsToOwnListener(t *testing.T) {
	srv, hits, tokens := server(t)
	if err := get(Client(5*time.Second), srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 || tokens.Load() != 1 {
		t.Fatalf("hits %d tokens %d", hits.Load(), tokens.Load())
	}
}

func TestClientWithholdsFromForeignListener(t *testing.T) {
	srv, hits, _ := server(t)
	err := get(client(5*time.Second, Self()+1), srv.URL+"/")
	if !errors.Is(err, ErrForeignOwner) || !Refused(err) {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(err.Error(), "the token was not sent") {
		t.Errorf("message does not say the token was withheld: %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the server saw %d requests", n)
	}
}

func TestClientRefusesOffMachineBeforeDialling(t *testing.T) {
	start := time.Now()
	err := get(Client(5*time.Second), "http://192.0.2.1:8098/")
	if !errors.Is(err, ErrNotLoopback) {
		t.Fatalf("got %v", err)
	}
	// 192.0.2.0/24 is unroutable; a dial attempt would sit out the timeout.
	if time.Since(start) > time.Second {
		t.Fatal("refused only after trying to connect")
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	srv, hits, _ := server(t)
	err := get(Client(5*time.Second), srv.URL+"/redirect")
	if !errors.Is(err, errRedirect) {
		t.Fatalf("got %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("the server saw %d requests, want only the first", n)
	}
}
