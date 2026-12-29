package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
)

// On macOS the proxies and MCP gateways listen on loopback TCP ports, which
// every user of the machine can connect to. An ownedListener serves only
// processes of the user nsctl runs as (ADR 0012). Linux uses unix sockets in
// a private directory instead.
type ownedListener struct {
	net.Listener
	refused func(reason string) // for the audit log

	mu     sync.Mutex
	conns  map[*ownedConn]struct{}
	closed bool
}

func newOwnedListener(l net.Listener, refused func(string)) *ownedListener {
	return &ownedListener{Listener: l, refused: refused, conns: map[*ownedConn]struct{}{}}
}

func (l *ownedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		tc, ok := c.(*net.TCPConn)
		if !ok {
			c.Close()
			return nil, fmt.Errorf("unexpected connection type %T", c)
		}
		oc := &ownedConn{TCPConn: tc, l: l}
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			c.Close()
			continue
		}
		l.conns[oc] = struct{}{}
		l.mu.Unlock()
		return oc, nil
	}
}

// closeAll stops listening and ends every connection, tunnels included.
func (l *ownedListener) closeAll() {
	_ = l.Listener.Close()
	l.mu.Lock()
	l.closed = true
	conns := make([]*ownedConn, 0, len(l.conns))
	for c := range l.conns {
		conns = append(conns, c)
	}
	l.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// ownedConn checks who is at the other end before the first byte is read, so
// a slow check does not hold up other connections.
type ownedConn struct {
	*net.TCPConn
	l    *ownedListener
	once sync.Once
	err  error
}

func (c *ownedConn) Read(b []byte) (int, error) {
	c.once.Do(func() {
		if c.err = checkPeer(c.TCPConn); c.err != nil {
			c.l.refused(c.err.Error())
			_ = c.Close()
		}
	})
	if c.err != nil {
		return 0, c.err
	}
	return c.TCPConn.Read(b)
}

func (c *ownedConn) Close() error {
	c.l.mu.Lock()
	delete(c.l.conns, c)
	c.l.mu.Unlock()
	return c.TCPConn.Close()
}

func checkPeer(c *net.TCPConn) error {
	remote, ok1 := c.RemoteAddr().(*net.TCPAddr)
	local, ok2 := c.LocalAddr().(*net.TCPAddr)
	if !ok1 || !ok2 {
		return errors.New("caller unknown: no TCP address")
	}
	uid, err := peerUID(remote, local)
	if err != nil {
		return fmt.Errorf("caller unknown: %w", err)
	}
	if uid != os.Getuid() {
		return fmt.Errorf("caller is another user (uid %d)", uid)
	}
	return nil
}

// Layout of macOS's net.inet.tcp.pcblist_n, the list netstat reads: a header,
// then records of {length, kind, ...}, each padded to 8 bytes. An xinpcb_n
// (ports and addresses) is followed by the xsocket_n (owner) of the same
// connection. From XNU bsd/netinet/in_pcb.h and bsd/sys/socketvar.h, which
// pack these structs to 4 bytes.
const (
	xsoSocket = 0x001
	xsoInpcb  = 0x010

	inpFport = 16 // big endian
	inpLport = 18
	inpFaddr = 48 // 16 bytes; an IPv4 address is in the last 4
	inpLaddr = 64
	inpMin   = 80
	soUID    = 64
	soMin    = 68
)

// findPeerUID returns the owner of the socket whose own address is remote and
// whose peer is local (both as nsctl sees them).
func findPeerUID(list []byte, remote, local *net.TCPAddr) (int, error) {
	r4, l4 := remote.IP.To4(), local.IP.To4()
	if r4 == nil || l4 == nil {
		return 0, errors.New("not an IPv4 connection")
	}
	le := binary.LittleEndian // every Mac
	if len(list) < 4 {
		return 0, errors.New("empty connection list")
	}
	match := false
	for off := pad8(int(le.Uint32(list))); off >= 8 && off+8 <= len(list); {
		n, kind := int(le.Uint32(list[off:])), le.Uint32(list[off+4:])
		if n < 8 || off+n > len(list) {
			break // the closing header, or not the layout above
		}
		rec := list[off : off+n]
		switch kind {
		case xsoInpcb:
			match = n >= inpMin &&
				int(binary.BigEndian.Uint16(rec[inpLport:])) == remote.Port &&
				int(binary.BigEndian.Uint16(rec[inpFport:])) == local.Port &&
				net.IP(rec[inpLaddr+12:inpLaddr+16]).Equal(r4) &&
				net.IP(rec[inpFaddr+12:inpFaddr+16]).Equal(l4)
		case xsoSocket:
			if match {
				if n < soMin {
					return 0, errors.New("unknown layout of the connection list")
				}
				return int(le.Uint32(rec[soUID:])), nil
			}
		}
		off += pad8(n)
	}
	return 0, errors.New("connection not found in the system's list")
}

func pad8(n int) int { return (n + 7) &^ 7 }
