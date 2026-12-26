//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const soOriginalDst = 80 // Linux SOL_IP / SO_ORIGINAL_DST

type sockaddrIn struct {
	Family uint16
	Port   [2]byte
	Addr   [4]byte
	Zero   [8]byte
}

func getOriginalDstIPv4(conn net.Conn) (string, error) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return "", fmt.Errorf("not tcp conn")
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		return "", err
	}
	var dst string
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		var addr sockaddrIn
		size := uint32(unsafe.Sizeof(addr))
		_, _, errno := syscall.Syscall6(
			syscall.SYS_GETSOCKOPT,
			fd,
			syscall.SOL_IP,
			soOriginalDst,
			uintptr(unsafe.Pointer(&addr)),
			uintptr(unsafe.Pointer(&size)),
			0,
		)
		if errno != 0 {
			sockErr = errno
			return
		}
		ip := net.IPv4(addr.Addr[0], addr.Addr[1], addr.Addr[2], addr.Addr[3])
		port := binary.BigEndian.Uint16(addr.Port[:])
		dst = fmt.Sprintf("%s:%d", ip.String(), port)
	})
	if err != nil {
		return "", err
	}
	if sockErr != nil {
		return "", sockErr
	}
	return dst, nil
}

// isLocalTarget prevents accidental self-loop if SO_ORIGINAL_DST resolves to a local router interface.
func isLocalTarget(hostPort string) bool {
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		host = hostPort
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		var ifaceIP net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ifaceIP = v.IP
		case *net.IPAddr:
			ifaceIP = v.IP
		}
		if ifaceIP != nil && ifaceIP.Equal(ip) {
			return true
		}
	}
	return false
}

type peekedConn struct {
	net.Conn
	buf []byte
}

func (p *peekedConn) Read(b []byte) (int, error) {
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

func (p *peekedConn) CloseWrite() error {
	if tc, ok := p.Conn.(*net.TCPConn); ok {
		return tc.CloseWrite()
	}
	return nil
}

type chanListener struct {
	addr net.Addr
	ch   chan net.Conn
	done chan struct{}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c, ok := <-l.ch:
		if !ok {
			return nil, net.ErrClosed
		}
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

// looksLikeBilibiliVideoHTTP checks whether the peeked first HTTP packet on port 80
// is an acceleratable Bilibili VOD GET request (/upgcxcode/*.m4s|mp4|flv, non-mcdn).
func looksLikeBilibiliVideoHTTP(peek []byte) bool {
	idx := bytes.Index(peek, []byte("\r\n"))
	if idx <= 0 {
		return false
	}
	reqLine := string(peek[:idx])
	parts := strings.SplitN(reqLine, " ", 3)
	if len(parts) < 2 || parts[0] != "GET" {
		return false
	}
	rawURI := parts[1]
	path := rawURI
	rawQuery := ""
	if q := strings.IndexByte(rawURI, '?'); q >= 0 {
		path = rawURI[:q]
		rawQuery = rawURI[q+1:]
	}
	if !strings.Contains(path, "/upgcxcode/") || !IsMediaPath(path) {
		return false
	}
	if strings.Contains(strings.ToLower(rawQuery), "os=mcdn") || strings.HasPrefix(strings.ToLower(path), "/v1/resource/") {
		return false
	}
	return true
}

func spliceRawTCP(client net.Conn, origDst string) {
	defer client.Close()
	upstream, err := net.DialTimeout("tcp", origDst, 5*time.Second)
	if err != nil {
		return
	}
	defer upstream.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, client)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		if cw, ok := client.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

// startSmartPort80Listener peeks incoming redirected port-80 connections:
// - Bilibili VOD GETs (or traffic to virtualIP) go into Go's HTTP server for acceleration.
// - Everything else (WeChat mmtls, WebSockets, POSTs, APT, non-HTTP binary protocols) is raw-TCP spliced
//   directly to SO_ORIGINAL_DST with zero HTTP parsing and zero side effects.
func startSmartPort80Listener(rawLn net.Listener, virtualIP string) net.Listener {
	cl := &chanListener{
		addr: rawLn.Addr(),
		ch:   make(chan net.Conn, 64),
		done: make(chan struct{}),
	}
	go func() {
		defer close(cl.ch)
		for {
			conn, err := rawLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				origDst, origErr := getOriginalDstIPv4(c)
				// Connections to our virtual IP always go to the HTTP server.
				if origErr == nil && virtualIP != "" && strings.HasPrefix(origDst, virtualIP+":") {
					select {
					case cl.ch <- c:
					case <-cl.done:
						_ = c.Close()
					}
					return
				}

				// Peek initial bytes to classify Bilibili VOD vs arbitrary port-80 traffic.
				_ = c.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
				buf := make([]byte, 4096)
				n, rerr := c.Read(buf)
				_ = c.SetReadDeadline(time.Time{})
				if n <= 0 && rerr != nil {
					if ne, ok := rerr.(net.Error); ok && ne.Timeout() && origErr == nil && origDst != "" && !isLocalTarget(origDst) {
						// Server-speaks-first protocol on port 80: splice transparently.
						spliceRawTCP(c, origDst)
						return
					}
					_ = c.Close()
					return
				}
				pc := &peekedConn{Conn: c, buf: buf[:n]}

				if looksLikeBilibiliVideoHTTP(buf[:n]) || origErr != nil || origDst == "" {
					select {
					case cl.ch <- pc:
					case <-cl.done:
						_ = c.Close()
					}
					return
				}
				if isLocalTarget(origDst) {
					log.Printf("[port80] ignoring local loop to %s", origDst)
					_ = c.Close()
					return
				}
				spliceRawTCP(pc, origDst)
			}(conn)
		}
	}()
	return cl
}
