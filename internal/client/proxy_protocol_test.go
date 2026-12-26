package client

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

type proxyCase struct {
	name                string
	proxyIP, originLnIP string
	ipv4Only, ipv6Only  bool
	srcIP               string // interfaceOrIP passed to NewHTTPClient
	originIP            string // forced origin IP; empty targets domain speed.cloudflare.com
	wantPeerIP          string // client source IP expected at the proxy
}

// serveProxyConn accepts one client conn, validates target/source assertions,
// and tunnels solely to originAddr (our raw local origin listener, never the target).
// Errors are returned via the result channel; goroutines never call testing methods.
func serveProxyConn(ln net.Listener, scheme string, c proxyCase, originAddr string, cert tls.Certificate) error {
	conn, err := ln.Accept()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if p, l := conn.RemoteAddr().(*net.TCPAddr).IP, conn.LocalAddr().(*net.TCPAddr).IP; !p.Equal(net.ParseIP(c.wantPeerIP)) || !l.Equal(net.ParseIP(c.proxyIP)) {
		return fmt.Errorf("proxy peer/local IP = %v/%v, want %s/%s", p, l, c.wantPeerIP, c.proxyIP)
	}
	if scheme == "https" {
		// Advertise h2 so a custom proxy dialer offering origin ALPN negotiates h2 and is caught.
		tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}})
		if err := tc.Handshake(); err != nil {
			return fmt.Errorf("proxy TLS handshake: %w", err)
		}
		if np := tc.ConnectionState().NegotiatedProtocol; np != "" && np != "http/1.1" {
			return fmt.Errorf("outer proxy negotiated ALPN %q, want http/1.1", np)
		}
		conn = tc
	}
	br := bufio.NewReader(conn)
	wantHost := "speed.cloudflare.com"
	if c.originIP != "" {
		wantHost = c.originIP
	}
	var okReply []byte
	if scheme == "http" || scheme == "https" {
		req, err := http.ReadRequest(br)
		if err != nil {
			return fmt.Errorf("read CONNECT: %w", err)
		}
		if req.Method != http.MethodConnect || req.Host != net.JoinHostPort(wantHost, "443") {
			return fmt.Errorf("proxy got %s %q, want CONNECT %q", req.Method, req.Host, net.JoinHostPort(wantHost, "443"))
		}
		okReply = []byte("HTTP/1.1 200 Connection Established\r\n\r\n")
	} else {
		var g [2]byte
		if _, err := io.ReadFull(br, g[:]); err != nil {
			return err
		}
		methods := make([]byte, g[1])
		if _, err := io.ReadFull(br, methods); err != nil {
			return err
		}
		if g[0] != 5 || !slices.Contains(methods, 0) {
			return fmt.Errorf("socks5 greeting ver=%d methods=%v, want v5 no-auth", g[0], methods)
		}
		if _, err := conn.Write([]byte{5, 0}); err != nil {
			return err
		}
		var req [4]byte
		if _, err := io.ReadFull(br, req[:]); err != nil {
			return err
		}
		if req[0] != 5 || req[1] != 1 {
			return fmt.Errorf("socks5 ver/cmd=%d/%d, want 5/1 (CONNECT)", req[0], req[1])
		}
		atyp, host := req[3], ""
		switch atyp {
		case 1, 4:
			b := make([]byte, map[byte]int{1: 4, 4: 16}[atyp])
			if _, err := io.ReadFull(br, b); err != nil {
				return err
			}
			host = net.IP(b).String()
		case 3:
			var n [1]byte
			if _, err := io.ReadFull(br, n[:]); err != nil {
				return err
			}
			b := make([]byte, n[0])
			if _, err := io.ReadFull(br, b); err != nil {
				return err
			}
			host = string(b)
		default:
			return fmt.Errorf("socks5 unsupported atyp %#x", atyp)
		}
		var pb [2]byte
		if _, err := io.ReadFull(br, pb[:]); err != nil {
			return err
		}
		wantAtyp := byte(4)
		if c.originIP == "" {
			wantAtyp = 3 // domain ATYP: client delegated DNS to the proxy
		} else if net.ParseIP(wantHost).To4() != nil {
			wantAtyp = 1
		}
		if port := binary.BigEndian.Uint16(pb[:]); port != 443 || atyp != wantAtyp || host != wantHost {
			return fmt.Errorf("socks5 target atyp=%#x host=%q port=%d, want atyp=%#x host=%q port=443", atyp, host, port, wantAtyp, wantHost)
		}
		okReply = []byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	}
	up, err := net.DialTimeout("tcp", originAddr, 3*time.Second)
	if err != nil {
		return fmt.Errorf("dial local origin listener %s: %w", originAddr, err)
	}
	defer up.Close()
	_ = up.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write(okReply); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(up, br)
	}()
	_, _ = io.Copy(conn, up)
	_ = conn.Close()
	_ = up.Close()
	<-done
	return nil
}

func TestNewHTTPClientProxyProtocolRoundTrips(t *testing.T) {
	probe, probeErr := net.Listen("tcp", "[::1]:0")
	hasIPv6 := probeErr == nil
	if hasIPv6 {
		_ = probe.Close()
	}
	seed := httptest.NewTLSServer(http.NotFoundHandler())
	cert := seed.TLS.Certificates[0]
	seed.Close()

	cases := []proxyCase{
		{name: "domain_origin", proxyIP: "127.0.0.1", originLnIP: "127.0.0.1", wantPeerIP: "127.0.0.1"},
		{name: "forced_v4_explicit_v4_src", proxyIP: "127.0.0.1", originLnIP: "127.0.0.1", ipv4Only: true, srcIP: "127.0.0.1", originIP: "192.0.2.20", wantPeerIP: "127.0.0.1"},
		{name: "v4_src_v4_proxy_forced_v6_origin", proxyIP: "127.0.0.1", originLnIP: "127.0.0.1", ipv6Only: true, originIP: "2001:db8::20", wantPeerIP: "127.0.0.1"},
		{name: "v4_src_v4_proxy_to_v6_loopback", proxyIP: "127.0.0.1", originLnIP: "::1", ipv6Only: true, originIP: "::1", wantPeerIP: "127.0.0.1"},
		{name: "v6_loopback_src_via_v6_proxy", proxyIP: "::1", originLnIP: "::1", ipv6Only: true, originIP: "::1", wantPeerIP: "::1"},
		{name: "explicit_v4_src_v4_proxy_forced_v6", proxyIP: "127.0.0.1", originLnIP: "127.0.0.1", ipv6Only: true, srcIP: "127.0.0.1", originIP: "2001:db8::20", wantPeerIP: "127.0.0.1"},
	}
	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		for _, c := range cases {
			t.Run(scheme+"/"+c.name, func(t *testing.T) {
				if !hasIPv6 && (c.proxyIP == "::1" || c.originLnIP == "::1") {
					t.Skip("IPv6 loopback unavailable")
				}
				originLn, err := net.Listen("tcp", net.JoinHostPort(c.originLnIP, "0"))
				if err != nil {
					t.Fatal(err)
				}
				wantBody := "proxy-ok-" + scheme + "-" + c.name
				originCh := make(chan string, 1)
				originTS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet || r.Host != "speed.cloudflare.com" || r.TLS.ServerName != "speed.cloudflare.com" {
						originCh <- fmt.Sprintf("inner request mismatch: %s Host=%q SNI=%q", r.Method, r.Host, r.TLS.ServerName)
						return
					}
					originCh <- ""
					_, _ = io.WriteString(w, wantBody)
				}))
				_ = originTS.Listener.Close()
				originTS.Listener = originLn
				originTS.StartTLS()
				defer originTS.Close()

				proxyLn, err := net.Listen("tcp", net.JoinHostPort(c.proxyIP, "0"))
				if err != nil {
					t.Fatal(err)
				}
				defer proxyLn.Close()
				proxyCh := make(chan error, 1)
				go func() { proxyCh <- serveProxyConn(proxyLn, scheme, c, originLn.Addr().String(), cert) }()

				proxyURL := scheme + "://" + proxyLn.Addr().String()
				httpClient, err := NewHTTPClient(c.ipv4Only, c.ipv6Only, c.srcIP, true, c.originIP, proxyURL)
				if err != nil {
					t.Fatalf("NewHTTPClient(%s): %v", proxyURL, err)
				}
				httpClient.Timeout = 6 * time.Second
				defer httpClient.CloseIdleConnections()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://speed.cloudflare.com/cdn-cgi/trace", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Close = true // Connection: close so origin and tunnel close right after the response

				resp, doErr := httpClient.Do(req)
				var body []byte
				var readErr error
				if doErr == nil {
					body, readErr = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
				_ = proxyLn.Close()
				proxyErr := <-proxyCh
				originTS.Close()

				if doErr != nil || readErr != nil || proxyErr != nil {
					t.Fatalf("HTTPS GET via %s failed: do=%v read=%v proxy=%v", proxyURL, doErr, readErr, proxyErr)
				}
				if innerMsg := <-originCh; innerMsg != "" || resp.StatusCode != http.StatusOK || string(body) != wantBody {
					t.Fatalf("bad inner HTTPS result: status=%d body=%q want=%q originErr=%q", resp.StatusCode, body, wantBody, innerMsg)
				}
			})
		}
	}
}
