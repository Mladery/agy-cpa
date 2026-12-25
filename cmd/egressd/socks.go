package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

const (
	socksVersion    = 5
	socksAuthNone   = 0
	socksAuthUser   = 2
	socksAuthReject = 0xFF

	socksCmdConnect = 1

	socksRepOK              = 0
	socksRepGeneralFailure  = 1
	socksRepNetworkUnreach  = 3
	socksRepHostUnreach     = 4
	socksRepConnRefused     = 5
	socksRepCmdNotSupported = 7
	socksRepAddrType        = 8
)

// serveSOCKS accepts SOCKS5 clients on ln forever. The client username is the
// credential key; it decides which egress node the stream leaves through.
func (p *proxy) serveSOCKS(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			p.logf("accept: %v", err)
			continue
		}
		go p.handleSOCKS(conn)
	}
}

func (p *proxy) handleSOCKS(client net.Conn) {
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(30 * time.Second))

	cred, dest, err := socksHandshake(client)
	if err != nil {
		p.logf("socks handshake from %s: %v", client.RemoteAddr(), err)
		return
	}
	if cred == "" {
		// Anonymous clients cannot be routed: every stream must name the
		// credential it belongs to, otherwise the pool cannot keep IP affinity.
		writeSocksReply(client, socksRepGeneralFailure)
		p.logf("socks: anonymous client %s rejected", client.RemoteAddr())
		return
	}

	node, err := p.pick(cred)
	if err != nil {
		writeSocksReply(client, socksRepGeneralFailure)
		p.logf("socks: cred=%s no egress: %v", shortKey(cred), err)
		return
	}

	up, err := dialTarget(node, dest, 20*time.Second)
	if err != nil {
		writeSocksReply(client, socksRepHostUnreach)
		p.reportFailure(cred, node, reasonTransport, err.Error())
		p.logf("socks: cred=%s node=%s dial %s: %v", shortKey(cred), node.Name, dest, err)
		return
	}
	defer up.Close()

	if err := writeSocksReply(client, socksRepOK); err != nil {
		return
	}
	_ = client.SetDeadline(time.Time{})

	track := p.trackConn(cred, node, client, up)
	relay(client, up)
	track.close()
}

// socksHandshake performs method negotiation, optional user/pass auth and the
// CONNECT request. It returns the credential key and the destination address.
func socksHandshake(c net.Conn) (string, string, error) {
	br := make([]byte, 2)
	if _, err := io.ReadFull(c, br); err != nil {
		return "", "", err
	}
	if br[0] != socksVersion {
		return "", "", fmt.Errorf("unsupported socks version %d", br[0])
	}
	methods := make([]byte, int(br[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return "", "", err
	}
	wantsUser := false
	for _, m := range methods {
		if m == socksAuthUser {
			wantsUser = true
			break
		}
	}
	if !wantsUser {
		_, _ = c.Write([]byte{socksVersion, socksAuthReject})
		return "", "", errors.New("client offers no username/password auth")
	}
	if _, err := c.Write([]byte{socksVersion, socksAuthUser}); err != nil {
		return "", "", err
	}

	// RFC 1929 username/password sub-negotiation.
	head := make([]byte, 2)
	if _, err := io.ReadFull(c, head); err != nil {
		return "", "", err
	}
	ulen := int(head[1])
	user := make([]byte, ulen)
	if _, err := io.ReadFull(c, user); err != nil {
		return "", "", err
	}
	plenBuf := make([]byte, 1)
	if _, err := io.ReadFull(c, plenBuf); err != nil {
		return "", "", err
	}
	pass := make([]byte, int(plenBuf[0]))
	if _, err := io.ReadFull(c, pass); err != nil {
		return "", "", err
	}
	if _, err := c.Write([]byte{1, 0}); err != nil { // auth success
		return "", "", err
	}
	cred := string(user)
	if cred == "" {
		return "", "", errors.New("empty username")
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil {
		return "", "", err
	}
	if req[0] != socksVersion {
		return "", "", fmt.Errorf("unsupported socks version %d in request", req[0])
	}
	if req[1] != socksCmdConnect {
		writeSocksReply(c, socksRepCmdNotSupported)
		return "", "", fmt.Errorf("unsupported socks command %d", req[1])
	}
	host, err := readSocksAddr(c, req[3])
	if err != nil {
		writeSocksReply(c, socksRepAddrType)
		return "", "", err
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(c, pb); err != nil {
		return "", "", err
	}
	port := int(binary.BigEndian.Uint16(pb))
	return cred, net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func readSocksAddr(c net.Conn, atyp byte) (string, error) {
	switch atyp {
	case 1:
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		return net.IP(b).String(), nil
	case 4:
		b := make([]byte, 16)
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		return net.IP(b).String(), nil
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return "", err
		}
		b := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		return string(b), nil
	default:
		return "", fmt.Errorf("unsupported address type %d", atyp)
	}
}

func writeSocksReply(c net.Conn, rep byte) error {
	// BND.ADDR is always 0.0.0.0:0 — clients ignore it for CONNECT.
	_, err := c.Write([]byte{socksVersion, rep, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}

// relay copies bytes both ways and returns when either side finishes.
func relay(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		if c, ok := a.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		if c, ok := b.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
	}()
	wg.Wait()
}

// connTracker holds every live stream so a node blacklist can tear them down at
// once: a migration must take effect immediately instead of waiting for clients
// to time out on a dead path.
type connTracker struct {
	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

type trackedConn struct {
	owner  *connTracker
	cred   string
	node   string
	client net.Conn
	up     net.Conn
	once   sync.Once
}

func newConnTracker() *connTracker {
	return &connTracker{conns: make(map[*trackedConn]struct{})}
}

func (t *connTracker) add(tc *trackedConn) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.conns[tc] = struct{}{}
	t.mu.Unlock()
}

func (t *connTracker) remove(tc *trackedConn) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.conns, tc)
	t.mu.Unlock()
}

func (t *connTracker) closeNode(node string) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	victims := make([]*trackedConn, 0, 8)
	for tc := range t.conns {
		if tc.node == node {
			victims = append(victims, tc)
		}
	}
	t.mu.Unlock()
	for _, tc := range victims {
		tc.close()
	}
	return len(victims)
}

func (t *connTracker) count() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.conns)
}

func (tc *trackedConn) close() {
	tc.once.Do(func() {
		_ = tc.client.Close()
		_ = tc.up.Close()
		tc.owner.remove(tc)
	})
}

func (p *proxy) trackConn(cred string, node *Node, client, up net.Conn) *trackedConn {
	tc := &trackedConn{owner: p.conns, cred: cred, node: node.Name, client: client, up: up}
	p.conns.add(tc)
	return tc
}
