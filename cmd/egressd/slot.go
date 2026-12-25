package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// dialTarget opens one stream to dest through the slot's loopback listener.
//
// The listener is a mihomo "mixed" inbound, so the handshake is plain SOCKS5
// with no authentication: the pool owns egress selection and the listener is
// bound to 127.0.0.1, so there is nobody else to authenticate against.
func dialTarget(node *Node, dest string, timeout time.Duration) (net.Conn, error) {
	if node == nil {
		return nil, fmt.Errorf("no slot assigned")
	}
	d := net.Dialer{Timeout: timeout}
	c, err := d.Dial("tcp", node.addr())
	if err != nil {
		return nil, fmt.Errorf("slot %s: %w", node.Name, err)
	}
	if err := socks5Connect(c, dest, timeout); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("slot %s: %w", node.Name, err)
	}
	return c, nil
}

// socks5Connect performs the client half of RFC 1928 CONNECT and leaves the
// stream positioned at the first byte of payload.
func socks5Connect(c net.Conn, dest string, timeout time.Duration) error {
	if timeout > 0 {
		_ = c.SetDeadline(time.Now().Add(timeout))
	}

	// Greeting: version 5, one method offered, "no authentication".
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	var head [2]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return fmt.Errorf("greeting reply: %w", err)
	}
	if head[0] != 5 {
		return fmt.Errorf("unexpected version %d in greeting", head[0])
	}
	if head[1] != 0 {
		return fmt.Errorf("listener demands auth method %d", head[1])
	}

	host, portStr, err := net.SplitHostPort(dest)
	if err != nil {
		return fmt.Errorf("bad destination %q: %w", dest, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return fmt.Errorf("bad destination port in %q", dest)
	}

	req := make([]byte, 0, 262)
	req = append(req, 5, 1, 0) // VER, CMD=CONNECT, RSV
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			req = append(req, 1)
			req = append(req, v4...)
		} else {
			req = append(req, 4)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			return fmt.Errorf("destination hostname length %d out of range", len(host))
		}
		req = append(req, 3, byte(len(host)))
		req = append(req, host...)
	}
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(port))
	req = append(req, pb[:]...)
	if _, err := c.Write(req); err != nil {
		return err
	}

	var reply [4]byte
	if _, err := io.ReadFull(c, reply[:]); err != nil {
		return fmt.Errorf("connect reply: %w", err)
	}
	if reply[0] != 5 {
		return fmt.Errorf("unexpected version %d in connect reply", reply[0])
	}
	if reply[1] != 0 {
		return fmt.Errorf("connect refused (rep=%d)", reply[1])
	}

	// Drain the bound address; leaving it unread would corrupt the first read.
	var skip int
	switch reply[3] {
	case 1:
		skip = 4
	case 4:
		skip = 16
	case 3:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return err
		}
		skip = int(l[0])
	default:
		return fmt.Errorf("unknown bound address type %d", reply[3])
	}
	if _, err := io.ReadFull(c, make([]byte, skip+2)); err != nil {
		return err
	}
	return c.SetDeadline(time.Time{})
}
