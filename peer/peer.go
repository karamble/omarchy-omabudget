// Package peer confirms, before a credential is sent, which user owns the
// server side of a loopback connection.
//
// A daemon that is down or restarting leaves its port free, and any program on
// the machine can bind it and wait for the next request's bearer token. The
// kernel's socket tables record the owner of every socket, and any process may
// read them, so the answer comes from the kernel rather than from whoever is
// listening and cannot be forged by it. The check runs against the connection
// the credential will travel on, after it is established and before a byte is
// written, so nothing can change hands between the check and the send.
//
// Only loopback is checked: the tables describe this machine and nothing else.
package peer

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNotLoopback means a connection or an address is not on this machine,
	// where the socket tables cannot vouch for it.
	ErrNotLoopback = errors.New("not a loopback address")
	// ErrForeignOwner means the listener belongs to a user that may not
	// receive the credential.
	ErrForeignOwner = errors.New("the listener belongs to another user")
	// ErrUnknownOwner means the server side of a connection could not be found
	// in the socket tables, so its owner is not known.
	ErrUnknownOwner = errors.New("the listener's owner could not be confirmed")
)

// tables are the kernel's TCP socket listings. A connection dialled over IPv4
// to a dual-stack listener is accepted by an IPv6 socket and listed in the
// IPv6 table under a v4-mapped address, so both are read whatever was dialled.
var tables = []string{"/proc/net/tcp", "/proc/net/tcp6"}

// The server side of a connection exists in the kernel once the handshake
// completes, accepted or not. connect() returns after sending the final ACK,
// and on loopback the listener has nearly always processed it by then; the
// retries cover a busy machine.
const (
	settleTries = 25
	settleStep  = 2 * time.Millisecond
)

// Socket states, as the tables print them. Only a live connection counts: a
// TIME_WAIT entry is printed with uid 0 whoever owned it.
const (
	stateEstablished = "01"
	stateSynRecv     = "03"
)

// Self is the user running this process.
func Self() uint32 { return uint32(os.Getuid()) }

// Refused reports whether err is one of this package's refusals, as opposed to
// a connection that simply failed.
func Refused(err error) bool {
	return errors.Is(err, ErrForeignOwner) || errors.Is(err, ErrUnknownOwner) ||
		errors.Is(err, ErrNotLoopback)
}

// RequireLoopback fails unless addr's host is a loopback address or
// "localhost". A daemon uses it to refuse a listen address off this machine,
// and a client to refuse one before dialling.
func RequireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotLoopback, err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrNotLoopback, addr)
}

// Check fails unless the server side of conn, a loopback TCP connection made
// by this process, belongs to one of the allowed users.
func Check(conn net.Conn, allowed ...uint32) error {
	uid, err := Owner(conn)
	if err != nil {
		return err
	}
	if slices.Contains(allowed, uid) {
		return nil
	}
	return fmt.Errorf("%w: %s is held by %s", ErrForeignOwner, conn.RemoteAddr(), describe(uid))
}

// Owner returns the user that owns the server side of conn.
func Owner(conn net.Conn) (uint32, error) {
	local, lok := conn.LocalAddr().(*net.TCPAddr)
	remote, rok := conn.RemoteAddr().(*net.TCPAddr)
	if !lok || !rok {
		return 0, fmt.Errorf("%w: %s is not a TCP connection", ErrNotLoopback, conn.RemoteAddr())
	}
	if !remote.IP.IsLoopback() {
		return 0, fmt.Errorf("%w: %s", ErrNotLoopback, remote)
	}
	for try := 0; ; try++ {
		uid, found, err := lookup(remote, local)
		if err != nil {
			return 0, err
		}
		if found {
			return uid, nil
		}
		if try == settleTries {
			return 0, fmt.Errorf("%w: no socket table entry for the server side of %s",
				ErrUnknownOwner, remote)
		}
		time.Sleep(settleStep)
	}
}

// describe names a user for a refusal, falling back to the bare id.
func describe(uid uint32) string {
	id := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(id); err == nil && u.Username != "" {
		return fmt.Sprintf("user %s (uid %s)", u.Username, id)
	}
	return "uid " + id
}

// lookup finds the entry whose local end is server and whose remote end is
// client: the server's own view of this connection. The client's view is in
// the same table with the ends swapped, and is never the one matched.
func lookup(server, client *net.TCPAddr) (uint32, bool, error) {
	for _, path := range tables {
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, false, fmt.Errorf("%w: %v", ErrUnknownOwner, err)
		}
		uid, found, err := scan(f, server, client)
		f.Close()
		if err != nil || found {
			return uid, found, err
		}
	}
	return 0, false, nil
}

// scan reads one table. The columns are: slot, local address, remote address,
// state, queues, timer, retransmits, uid, timeout, inode.
func scan(r io.Reader, server, client *net.TCPAddr) (uint32, bool, error) {
	sc := bufio.NewScanner(r)
	sc.Scan() // the header line
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 || (f[3] != stateEstablished && f[3] != stateSynRecv) {
			continue
		}
		lip, lport, err := parseAddr(f[1])
		if err != nil || lport != server.Port || !lip.Equal(server.IP) {
			continue
		}
		rip, rport, err := parseAddr(f[2])
		if err != nil || rport != client.Port || !rip.Equal(client.IP) {
			continue
		}
		uid, err := strconv.ParseUint(f[7], 10, 32)
		if err != nil {
			return 0, false, fmt.Errorf("%w: malformed uid %q", ErrUnknownOwner, f[7])
		}
		return uint32(uid), true, nil
	}
	if err := sc.Err(); err != nil {
		return 0, false, fmt.Errorf("%w: %v", ErrUnknownOwner, err)
	}
	return 0, false, nil
}

// parseAddr decodes a table address, "0100007F:1F9A" or its 32-digit IPv6
// form. The kernel prints each 32-bit word of the address as an integer in
// host byte order, so every word is read as written and stored back in host
// order to recover the bytes.
func parseAddr(s string) (net.IP, int, error) {
	host, port, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, fmt.Errorf("no port in %q", s)
	}
	raw, err := hex.DecodeString(host)
	if err != nil || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
		return nil, 0, fmt.Errorf("bad address %q", host)
	}
	p, err := strconv.ParseUint(port, 16, 16)
	if err != nil {
		return nil, 0, fmt.Errorf("bad port %q", port)
	}
	ip := make(net.IP, len(raw))
	for i := 0; i < len(raw); i += 4 {
		binary.NativeEndian.PutUint32(ip[i:], binary.BigEndian.Uint32(raw[i:]))
	}
	return ip, int(p), nil
}
