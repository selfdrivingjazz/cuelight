package importer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	errPublic = publicError("The URL or a redirect is not a public address. Use a public HTTPS URL without credentials.")
	errDNS    = publicError("Could not resolve the site's hostname.")
	errHTTPS  = publicError("Use HTTPS for the URL and all page redirects.")
)

// Exclude special-use ranges that IsGlobalUnicast includes (CGNAT, NAT64,
// documentation, benchmarking, transition networks and special assignments).
var special = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"), netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2620:4f:8000::/48"),
	netip.MustParsePrefix("3fff::/20"),
}

var globalV6 = netip.MustParsePrefix("2000::/3")

func public(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !globalV6.Contains(ip)) {
		return false
	}
	for _, prefix := range special {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

type lookup func(context.Context, string, string) ([]netip.Addr, error)

func resolve(ctx context.Context, host string, dns lookup) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if !public(ip) {
			return nil, errPublic
		}
		return []netip.Addr{ip}, nil
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !strings.Contains(host, ".") || len(host) > 253 {
		return nil, errPublic
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return nil, errPublic
		}
		for _, c := range label {
			if c != '-' && !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') {
				return nil, errPublic
			}
		}
	}
	// Reject alternate (octal, hex, abbreviated) IPv4 forms accepted by browsers.
	suffix := host[strings.LastIndexByte(host, '.')+1:]
	if suffix[0] < 'a' {
		return nil, errPublic
	}
	switch suffix {
	case "localhost", "localdomain", "local", "internal", "lan", "corp", "home", "arpa", "test", "invalid", "example", "onion", "alt":
		return nil, errPublic
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := dns(ctx, "ip", host+".")
	if timeout(err) {
		return nil, context.DeadlineExceeded
	}
	if err != nil || len(ips) == 0 {
		return nil, errDNS
	}
	for _, ip := range ips {
		if !public(ip) {
			return nil, errPublic
		}
	}
	return ips, nil
}

// ValidateURL validates an authored URL. A preflight is not a connection grant:
// downloads must also resolve, check all answers and pin each actual dial below.
func ValidateURL(ctx context.Context, raw string) error {
	_, err := publicURL(ctx, raw)
	return err
}

func publicURL(ctx context.Context, raw string) (*url.URL, error) {
	u, err := parseURL(raw)
	if err != nil {
		return nil, err
	}
	_, err = resolve(ctx, u.Hostname(), net.DefaultResolver.LookupNetIP)
	return u, err
}

func parseURL(raw string) (*url.URL, error) {
	if len(raw) > 8192 || strings.ContainsAny(raw, "\\\r\n\t ") {
		return nil, errPublic
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
		return nil, errPublic
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errPublic
		}
	}
	return u, nil
}

// Each worker gets a short-lived SOCKS5h endpoint. Hostnames, including every
// redirect, manifest and segment host, come here instead of being resolved in
// the extractor. Only numeric addresses from this lookup reach the dialer.
type gateway struct {
	dns  lookup
	dial func(context.Context, string, string) (net.Conn, error)
}

func newGateway() gateway {
	return gateway{dns: net.DefaultResolver.LookupNetIP, dial: (&net.Dialer{Timeout: 10 * time.Second}).DialContext}
}

func (g gateway) connect(ctx context.Context, host string, port uint16) (net.Conn, error) {
	ips, err := resolve(ctx, host, g.dns)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		var conn net.Conn
		conn, err = g.dial(ctx, "tcp", netip.AddrPortFrom(ip.Unmap(), port).String())
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
}

func (g gateway) proxy(ctx context.Context, limit int64, run func(context.Context, string, int) error) error {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return errors.New("could not start the download proxy")
	}
	defer ln.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	password := rand.Text()
	var remaining atomic.Int64
	remaining.Store(limit)
	active := make(chan struct{}, 16)
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case active <- struct{}{}:
			default:
				client.Close()
				continue
			}
			go func() {
				defer func() { <-active }()
				defer client.Close()
				stop := context.AfterFunc(ctx, func() { client.Close() })
				defer stop()
				client.SetDeadline(time.Now().Add(5 * time.Second))
				host, port, err := socksRequest(client, password)
				if err != nil {
					return
				}
				upstream, err := g.connect(ctx, host, port)
				if err != nil {
					if errors.Is(err, errPublic) {
						cancel(errPublic)
					}
					return
				}
				defer upstream.Close()
				stopUpstream := context.AfterFunc(ctx, func() { upstream.Close() })
				defer stopUpstream()
				client.SetDeadline(time.Time{})
				if _, err := client.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
					return
				}
				go func() {
					io.Copy(upstream, client)
					upstream.Close()
				}()
				_, err = io.Copy(quota{client, &remaining}, upstream)
				if errors.Is(err, errSize) {
					cancel(errSize)
				}
			}()
		}
	}()
	err = run(ctx, "socks5h://worker:"+password+"@"+ln.Addr().String(), ln.Addr().(*net.TCPAddr).Port)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

type quota struct {
	out       io.Writer
	remaining *atomic.Int64
}

func (q quota) Write(p []byte) (int, error) {
	if q.remaining.Add(-int64(len(p))) < 0 {
		return 0, errSize
	}
	return q.out.Write(p)
}

// RFC 1928/1929: username/password, CONNECT only. No unauthenticated relay,
// UDP association or listener. A single request consumes at most 1 KiB.
func socksRequest(conn io.ReadWriter, password string) (string, uint16, error) {
	var buf [513]byte
	read := func(n int) bool { _, err := io.ReadFull(conn, buf[:n]); return err == nil }
	if !read(2) || buf[0] != 5 {
		return "", 0, errPublic
	}
	n := int(buf[1])
	if !read(n) || !bytes.Contains(buf[:n], []byte{2}) {
		return "", 0, errPublic
	}
	if _, err := conn.Write([]byte{5, 2}); err != nil {
		return "", 0, err
	}
	if !read(9+len(password)) || string(buf[:8]) != "\x01\x06worker" || int(buf[8]) != len(password) || string(buf[9:9+len(password)]) != password {
		return "", 0, errPublic
	}
	if _, err := conn.Write([]byte{1, 0}); err != nil {
		return "", 0, err
	}
	if !read(4) || buf[0] != 5 || buf[1] != 1 || buf[2] != 0 {
		return "", 0, errPublic
	}
	var host string
	switch buf[3] {
	case 1, 4:
		n := 4
		if buf[3] == 4 {
			n = 16
		}
		if !read(n) {
			return "", 0, errPublic
		}
		host = net.IP(buf[:n]).String()
	case 3:
		if !read(1) {
			return "", 0, errPublic
		}
		n := int(buf[0])
		if !read(n) {
			return "", 0, errPublic
		}
		host = string(buf[:n])
	default:
		return "", 0, errPublic
	}
	if !read(2) || binary.BigEndian.Uint16(buf[:2]) == 0 {
		return "", 0, errPublic
	}
	return host, binary.BigEndian.Uint16(buf[:2]), nil
}
