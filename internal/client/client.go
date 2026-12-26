package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gwatts/rootcerts"
	"github.com/miekg/dns"
)

// BrowserTransport wraps an http.RoundTripper and adds browser-mimicking headers.
type BrowserTransport struct {
	Transport     *http.Transport
	OriginIP      string
	RewriteOrigin bool
}

// CloseIdleConnections forwards connection cleanup to the underlying transport.
func (t *BrowserTransport) CloseIdleConnections() {
	if t != nil && t.Transport != nil {
		t.Transport.CloseIdleConnections()
	}
}

type dialTarget struct {
	ip      string
	network string
}

type localAddrs struct {
	interfaceName string
	ipv4          *net.TCPAddr
	ipv6          *net.TCPAddr
}

// resolvedHostTTL bounds how long a successful lookup is reused by one client.
const resolvedHostTTL = 5 * time.Minute

// resolveTimeout bounds a shared lookup that outlives the dial that started it.
const resolveTimeout = 30 * time.Second

const (
	tlsHandshakeTimeout    = 10 * time.Second
	maxDoHResponseSize     = 65535 // Maximum wire-format DNS message size (RFC 1035).
	dohLookupTimeout       = 8 * time.Second
	directDNSLookupTimeout = 5 * time.Second
	systemLookupTimeout    = 10 * time.Second
	familyGraceTimeout     = 750 * time.Millisecond
)

// Share the read-only pool across the trace request, DoH and all colo probes.
var defaultRootCAs = sync.OnceValue(func() *x509.CertPool {
	system, _ := x509.SystemCertPool()
	return rootsWithFallback(system)
})

func rootsWithFallback(system *x509.CertPool) *x509.CertPool {
	// An explicitly configured trust store must not be widened, even if empty.
	if os.Getenv("SSL_CERT_FILE") != "" || os.Getenv("SSL_CERT_DIR") != "" {
		return system
	}
	// Unix can return an empty pool without an error. Equal distinguishes it
	// from native Windows/macOS verifiers, which also expose no Subjects.
	fallback := x509.NewCertPool()
	if system != nil && !system.Equal(fallback) {
		return system
	}
	// Linux release binaries don't search Termux's ca-certificates path.
	if prefix := os.Getenv("PREFIX"); os.Getenv("TERMUX_VERSION") != "" && filepath.IsAbs(prefix) {
		pem, err := os.ReadFile(filepath.Join(prefix, "etc", "tls", "cert.pem"))
		if err == nil && fallback.AppendCertsFromPEM(pem) {
			return fallback
		}
	}
	return rootcerts.ServerCertPool()
}

// resolveCache deduplicates DNS work for a single HTTP client. Without it every
// new connection (each worker, retry, latency probe) re-ran the parallel DoH
// race, costing several TLS handshakes per dial.
type resolveCache struct {
	mu      sync.Mutex
	entries map[string]*resolveEntry
}

type resolveEntry struct {
	done    chan struct{}
	ips     []net.IP
	err     error
	expires time.Time
}

// lookup returns the current entry for key, or runs resolve once for all concurrent
// callers. The shared resolution is detached from any single caller's
// cancellation; each caller still stops waiting when its own ctx ends.
// Failures are not cached.
func (c *resolveCache) lookup(ctx context.Context, key string, resolve func(context.Context) ([]net.IP, error)) (*resolveEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	entry, ok := c.entries[key]
	if ok {
		select {
		case <-entry.done:
			if entry.err != nil || time.Now().After(entry.expires) {
				ok = false
			}
		default:
		}
	}
	if !ok {
		entry = &resolveEntry{done: make(chan struct{})}
		if c.entries == nil {
			c.entries = make(map[string]*resolveEntry)
		}
		c.entries[key] = entry
		resolveCtx, cancelResolve := context.WithTimeout(context.WithoutCancel(ctx), resolveTimeout)
		go func() {
			defer cancelResolve()
			ips, err := resolve(resolveCtx)
			c.mu.Lock()
			entry.ips, entry.err = ips, err
			entry.expires = time.Now().Add(resolvedHostTTL)
			if err != nil && c.entries[key] == entry {
				delete(c.entries, key)
			}
			c.mu.Unlock()
			close(entry.done)
		}()
	}
	c.mu.Unlock()

	select {
	case <-entry.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.err != nil {
			return nil, entry.err
		}
		return entry, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A late dial failure must not evict a newer result fetched by another worker.
func (c *resolveCache) invalidate(key string, failed *resolveEntry) {
	c.mu.Lock()
	if c.entries[key] == failed {
		delete(c.entries, key)
	}
	c.mu.Unlock()
}

func usableResolvedIP(ip net.IP, allowLoopback bool) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	return allowLoopback || !ip.IsLoopback()
}

func parseProxyURL(proxyAddress string) (*url.URL, error) {
	proxyAddress = strings.TrimSpace(proxyAddress)
	if proxyAddress == "" {
		return nil, nil
	}
	if !strings.Contains(proxyAddress, "://") {
		proxyAddress = "http://" + proxyAddress
	}

	parsed, err := url.Parse(proxyAddress)
	if err != nil {
		// url.Error includes the raw URL, which can contain userinfo credentials.
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			return nil, fmt.Errorf("invalid proxy URL: %w", urlErr.Err)
		}
		return nil, errors.New("invalid proxy URL")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)

	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", parsed.Scheme)
	}
	if parsed.Hostname() == "" {
		return nil, errors.New("proxy URL must include a host")
	}

	return parsed, nil
}

func proxyFunc(proxyAddress string) (func(*http.Request) (*url.URL, error), error) {
	parsed, err := parseProxyURL(proxyAddress)
	if err != nil {
		return nil, err
	}
	if parsed == nil {
		return http.ProxyFromEnvironment, nil
	}
	return http.ProxyURL(parsed), nil
}

// EffectiveProxyURL returns the proxy URL that would be used for targetURL.
// An empty proxyAddress uses the standard HTTP(S)_PROXY/NO_PROXY environment.
func EffectiveProxyURL(proxyAddress, targetURL string) (*url.URL, error) {
	proxy, err := proxyFunc(proxyAddress)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}

	return proxy(req)
}

func effectiveProxyURL(proxy func(*http.Request) (*url.URL, error), targetURL string) (*url.URL, error) {
	req, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}

	proxyURL, err := proxy(req)
	if err != nil {
		return nil, err
	}
	return proxyURL, nil
}

func (t *BrowserTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if t.RewriteOrigin {
		if err := rewriteRequestForOrigin(clone, t.OriginIP); err != nil {
			return nil, err
		}
	}

	if clone.Header.Get("User-Agent") == "" {
		clone.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	}
	clone.Header.Set("Referer", "https://speed.cloudflare.com/")
	clone.Header.Set("Accept-Language", "en-US,en;q=0.9")
	clone.Header.Set("Accept", "*/*")
	clone.Header.Set("Cache-Control", "no-cache")

	return t.Transport.RoundTrip(clone)
}

func rewriteRequestForOrigin(req *http.Request, originIP string) error {
	if originIP == "" || req == nil || req.URL == nil || !strings.EqualFold(req.URL.Hostname(), "speed.cloudflare.com") {
		return nil
	}

	ip := net.ParseIP(originIP)
	if ip == nil {
		return fmt.Errorf("invalid origin IP: %s", originIP)
	}

	hostHeader := req.Host
	if hostHeader == "" {
		hostHeader = req.URL.Host
	}
	port := req.URL.Port()
	if port == "" {
		switch req.URL.Scheme {
		case "http":
			port = "80"
		default:
			port = "443"
		}
	}

	req.URL.Host = net.JoinHostPort(ip.String(), port)
	req.Host = hostHeader
	return nil
}

func (l *localAddrs) hasIPv4() bool {
	return l != nil && l.ipv4 != nil && l.ipv4.IP != nil
}

func (l *localAddrs) hasIPv6() bool {
	return l != nil && l.ipv6 != nil && l.ipv6.IP != nil
}

func (l *localAddrs) hasAny() bool {
	return l.hasIPv4() || l.hasIPv6()
}

func (l *localAddrs) getInterfaceName() string {
	if l == nil {
		return ""
	}
	return l.interfaceName
}

func (l *localAddrs) singleAddr() *net.TCPAddr {
	switch {
	case l == nil:
		return nil
	case l.hasIPv4() && !l.hasIPv6():
		return l.ipv4
	case l.hasIPv6() && !l.hasIPv4():
		return l.ipv6
	default:
		return nil
	}
}

func (l *localAddrs) addrForIP(ip net.IP) *net.TCPAddr {
	if l == nil || ip == nil {
		return nil
	}
	if ip.To4() != nil {
		return l.ipv4
	}
	return l.ipv6
}

func (l *localAddrs) resolveNetworkPreference(ipv4Only, ipv6Only bool) (bool, bool, string) {
	currentIpv4Only := ipv4Only
	currentIpv6Only := ipv6Only
	networkPreference := "tcp"

	switch {
	case currentIpv4Only:
		networkPreference = "tcp4"
	case currentIpv6Only:
		networkPreference = "tcp6"
	case l == nil:
		// No local binding requested; allow both families.
	case l.hasIPv4() && !l.hasIPv6():
		currentIpv4Only = true
		networkPreference = "tcp4"
	case l.hasIPv6() && !l.hasIPv4():
		currentIpv6Only = true
		networkPreference = "tcp6"
	}

	return currentIpv4Only, currentIpv6Only, networkPreference
}

func sourceFamilyMismatchError(targetIP net.IP, localAddr *net.TCPAddr) error {
	if targetIP == nil || localAddr == nil || localAddr.IP == nil {
		return nil
	}

	targetIsIPv4 := targetIP.To4() != nil
	localIsIPv4 := localAddr.IP.To4() != nil
	if targetIsIPv4 == localIsIPv4 {
		return nil
	}

	localFamily := "IPv6"
	targetFamily := "IPv6"
	if localIsIPv4 {
		localFamily = "IPv4"
	}
	if targetIsIPv4 {
		targetFamily = "IPv4"
	}

	return fmt.Errorf("cannot use %s origin IP %s with bound %s source address %s", targetFamily, targetIP.String(), localFamily, localAddr.IP.String())
}

func extractIP(addr net.Addr) net.IP {
	switch v := addr.(type) {
	case *net.IPNet:
		return v.IP
	case *net.IPAddr:
		return v.IP
	default:
		return nil
	}
}

func selectInterfaceAddrs(addrs []net.Addr, ifaceName string) *localAddrs {
	selected := &localAddrs{interfaceName: ifaceName}

	for _, addr := range addrs {
		ip := extractIP(addr)
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}

		if ipv4 := ip.To4(); ipv4 != nil {
			if !selected.hasIPv4() {
				selected.ipv4 = &net.TCPAddr{IP: ipv4, Port: 0}
			}
			continue
		}

		candidate := &net.TCPAddr{IP: ip, Port: 0}
		if ip.IsLinkLocalUnicast() {
			candidate.Zone = ifaceName
			if !selected.hasIPv6() {
				selected.ipv6 = candidate
			}
			continue
		}

		if !selected.hasIPv6() || selected.ipv6.IP.IsLinkLocalUnicast() {
			selected.ipv6 = candidate
		}
	}

	return selected
}

func getLocalAddrs(interfaceOrIP string, ipv4Only, ipv6Only bool) (*localAddrs, error) {
	if interfaceOrIP == "" {
		return nil, nil
	}

	if ip := net.ParseIP(interfaceOrIP); ip != nil {
		isIPv4 := ip.To4() != nil
		if ipv4Only && !isIPv4 {
			return nil, fmt.Errorf("provided IP %s is not IPv4, but --ipv4 flag was specified", interfaceOrIP)
		}
		if ipv6Only && isIPv4 {
			return nil, fmt.Errorf("provided IP %s is not IPv6, but --ipv6 flag was specified", interfaceOrIP)
		}

		selected := &localAddrs{}
		if isIPv4 {
			selected.ipv4 = &net.TCPAddr{IP: ip.To4(), Port: 0}
		} else {
			selected.ipv6 = &net.TCPAddr{IP: ip, Port: 0}
		}
		return selected, nil
	}

	iface, err := net.InterfaceByName(interfaceOrIP)
	if err != nil {
		return nil, fmt.Errorf("failed to find interface %q: %w", interfaceOrIP, err)
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return nil, fmt.Errorf("failed to get addresses for interface %q: %w", interfaceOrIP, err)
	}

	selected := selectInterfaceAddrs(addrs, iface.Name)

	switch {
	case ipv4Only:
		if !selected.hasIPv4() {
			return nil, fmt.Errorf("no suitable IPv4 IP address found for interface %q", interfaceOrIP)
		}
		return &localAddrs{interfaceName: selected.interfaceName, ipv4: selected.ipv4}, nil
	case ipv6Only:
		if !selected.hasIPv6() {
			return nil, fmt.Errorf("no suitable IPv6 IP address found for interface %q", interfaceOrIP)
		}
		return &localAddrs{interfaceName: selected.interfaceName, ipv6: selected.ipv6}, nil
	case !selected.hasAny():
		return nil, fmt.Errorf("no suitable IP address found for interface %q", interfaceOrIP)
	default:
		return selected, nil
	}
}

func buildOriginDialTarget(originIP string, localAddrs *localAddrs, ipv4Only, ipv6Only bool, viaProxy bool) (*dialTarget, error) {
	if originIP == "" {
		return nil, nil
	}

	targetIP := net.ParseIP(originIP)
	if targetIP == nil {
		return nil, fmt.Errorf("invalid origin IP: %s", originIP)
	}
	if targetIP.IsUnspecified() || targetIP.IsMulticast() {
		return nil, fmt.Errorf("origin IP %s must not be multicast or unspecified", originIP)
	}

	isIPv4 := targetIP.To4() != nil
	if ipv4Only && !isIPv4 {
		return nil, fmt.Errorf("origin IP %s is not IPv4, but --ipv4 flag was specified", originIP)
	}
	if ipv6Only && isIPv4 {
		return nil, fmt.Errorf("origin IP %s is not IPv6, but --ipv6 flag was specified", originIP)
	}

	// With a proxy active, the local source address binds to the proxy hop, not
	// the origin IP, so a source/origin family mismatch only applies direct.
	if !viaProxy {
		if tcpAddr := localAddrs.singleAddr(); tcpAddr != nil {
			if err := sourceFamilyMismatchError(targetIP, tcpAddr); err != nil {
				return nil, err
			}
		}
	}

	network := "tcp6"
	if isIPv4 {
		network = "tcp4"
	}

	return &dialTarget{
		ip:      targetIP.String(),
		network: network,
	}, nil
}

func hostPortKey(host, port string) string {
	return strings.ToLower(net.JoinHostPort(host, port))
}

func proxyURLDialAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	return hostPortKey(u.Hostname(), port)
}

// sameHostRedirectPolicy prevents cross-host, cross-port or cross-scheme redirects
// (including HTTPS downgrades) from reusing a client whose TLS config or origin
// rewrite is pinned to speed.cloudflare.com.
func sameHostRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 {
		origin := via[0].URL
		if !strings.EqualFold(req.URL.Host, origin.Host) ||
			!strings.EqualFold(req.URL.Scheme, origin.Scheme) {
			return http.ErrUseLastResponse
		}
	}
	return nil
}

// NewHTTPClient creates a new HTTP client.
// originIP allows binding to a specific destination IP (ignoring DNS).
func NewHTTPClient(ipv4OnlyFlag, ipv6OnlyFlag bool, interfaceOrIP string, insecureSkipVerify bool, originIP string, proxyAddress string) (*http.Client, error) {
	proxy, err := proxyFunc(proxyAddress)
	if err != nil {
		return nil, err
	}
	speedProxyURL, err := effectiveProxyURL(proxy, "https://speed.cloudflare.com/")
	if err != nil {
		return nil, err
	}
	httpProxyURL, err := effectiveProxyURL(proxy, "http://speed.cloudflare.com/")
	if err != nil {
		return nil, err
	}

	proxyDialAddrs := make(map[string]bool, 2)
	for _, u := range []*url.URL{speedProxyURL, httpProxyURL} {
		if u != nil {
			proxyDialAddrs[proxyURLDialAddr(u)] = true
		}
	}

	// Local source binding applies to each hop's family: HTTP and HTTPS proxy
	// hops may differ and bind to the proxy's family, while direct targets keep
	// --ipv4/--ipv6 filtering in DialContext. Keep all interface source families
	// so neither hop type loses its family; an explicit source IP only conflicts
	// with target family flags when a direct target hop can occur.
	localIPv4Only, localIPv6Only := false, false
	if net.ParseIP(interfaceOrIP) != nil && (speedProxyURL == nil || httpProxyURL == nil) {
		localIPv4Only, localIPv6Only = ipv4OnlyFlag, ipv6OnlyFlag
	}
	localAddrs, err := getLocalAddrs(interfaceOrIP, localIPv4Only, localIPv6Only)
	if err != nil {
		return nil, err
	}

	originDialTarget, err := buildOriginDialTarget(originIP, localAddrs, ipv4OnlyFlag, ipv6OnlyFlag, speedProxyURL != nil)
	if err != nil {
		return nil, err
	}

	transportProxy := proxy
	if speedProxyURL != nil && originIP != "" {
		// Origin rewriting changes the request URL to an IP. Keep the proxy
		// decision made for speed.cloudflare.com (including NO_PROXY rules).
		transportProxy = http.ProxyURL(speedProxyURL)
	}

	tlsClientConfig := &tls.Config{
		InsecureSkipVerify: insecureSkipVerify,
	}
	if originIP != "" {
		tlsClientConfig.ServerName = "speed.cloudflare.com"
	}
	if !insecureSkipVerify {
		tlsClientConfig.RootCAs = defaultRootCAs()
	}

	baseDialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	var socketControl func(network, address string, c syscall.RawConn) error
	if ifaceName := localAddrs.getInterfaceName(); ifaceName != "" {
		socketControl = func(network, address string, c syscall.RawConn) error {
			return BindSocketToDevice(network, address, ifaceName, c)
		}
	}
	dialWithLocalAddr := func(ctx context.Context, network, addr string, localAddr net.Addr) (net.Conn, error) {
		dialer := *baseDialer
		dialer.LocalAddr = localAddr
		dialer.Control = socketControl
		return dialer.DialContext(ctx, network, addr)
	}

	var dnsCache resolveCache

	transport := &http.Transport{
		Proxy: transportProxy,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid address format: %w", err)
			}
			isProxyDial := proxyDialAddrs[hostPortKey(host, port)]

			// Explicit origin IP override: bypass DNS for speed.cloudflare.com.
			// When a proxy is active, addr is the proxy and must not be replaced.
			addrIP := net.ParseIP(host)
			originIPMatch := false
			if originDialTarget != nil && addrIP != nil {
				originIPMatch = addrIP.Equal(net.ParseIP(originDialTarget.ip))
			}
			if originDialTarget != nil && !isProxyDial && (strings.EqualFold(host, "speed.cloudflare.com") || originIPMatch) {
				targetIP := net.ParseIP(originDialTarget.ip)
				localAddr := localAddrs.addrForIP(targetIP)
				if localAddrs != nil && localAddrs.hasAny() && localAddr == nil {
					return nil, fmt.Errorf("cannot use origin IP %s with the requested source binding", originDialTarget.ip)
				}
				return dialWithLocalAddr(ctx, originDialTarget.network, net.JoinHostPort(originDialTarget.ip, port), localAddr)
			}

			currentIpv4Only, currentIpv6Only, networkPreference := localAddrs.resolveNetworkPreference(ipv4OnlyFlag, ipv6OnlyFlag)
			if isProxyDial {
				// IPv4/IPv6 flags select the Cloudflare target family, not the
				// address family used for the local hop to a proxy.
				currentIpv4Only, currentIpv6Only, networkPreference = localAddrs.resolveNetworkPreference(false, false)
			}

			if ip := net.ParseIP(host); ip != nil {
				if ip.IsUnspecified() || ip.IsMulticast() {
					return nil, fmt.Errorf("target IP address %s is multicast or unspecified", host)
				}
				isIPv4 := ip.To4() != nil
				currentNetworkType := "tcp6"
				if isIPv4 {
					currentNetworkType = "tcp4"
				}

				if (networkPreference == "tcp4" && !isIPv4) || (networkPreference == "tcp6" && isIPv4) {
					return nil, fmt.Errorf("target IP address %s does not match required network type %s", host, networkPreference)
				}
				localAddr := localAddrs.addrForIP(ip)
				if localAddrs != nil && localAddrs.hasAny() && localAddr == nil {
					return nil, fmt.Errorf("target IP address %s does not match the requested source binding", host)
				}
				return dialWithLocalAddr(ctx, currentNetworkType, net.JoinHostPort(ip.String(), port), localAddr)
			}

			cacheKey := fmt.Sprintf("%s|%t|%t|%t", strings.ToLower(host), currentIpv4Only, currentIpv6Only, isProxyDial)
			entry, resolveErr := dnsCache.lookup(ctx, cacheKey, func(ctx context.Context) ([]net.IP, error) {
				return resolveHost(ctx, host, currentIpv4Only, currentIpv6Only, insecureSkipVerify, tlsClientConfig.RootCAs, localAddrs, isProxyDial)
			})
			if resolveErr != nil {
				return nil, fmt.Errorf("DNS resolution failed for %s: %w", host, resolveErr)
			}
			if len(entry.ips) == 0 {
				return nil, fmt.Errorf("DNS resolution failed: no usable IPs returned for %s", host)
			}

			var firstDialErr error
			for _, ip := range entry.ips {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				isIPv4 := ip.To4() != nil
				currentNetworkType := "tcp6"
				if isIPv4 {
					currentNetworkType = "tcp4"
				}

				if (networkPreference == "tcp4" && !isIPv4) || (networkPreference == "tcp6" && isIPv4) {
					continue
				}
				localAddr := localAddrs.addrForIP(ip)
				if localAddrs != nil && localAddrs.hasAny() && localAddr == nil {
					continue
				}

				// Bound per-IP attempts so one blackholed IP cannot stall the rest.
				dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				conn, dialErr := dialWithLocalAddr(dialCtx, currentNetworkType, net.JoinHostPort(ip.String(), port), localAddr)
				cancel()

				if dialErr == nil {
					return conn, nil
				}
				if firstDialErr == nil {
					firstDialErr = dialErr
				}
			}

			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dnsCache.invalidate(cacheKey, entry)
			return nil, fmt.Errorf("connection failed to all resolved IPs for %s:%s (first error: %v)", host, port, firstDialErr)
		},
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       tlsClientConfig,
	}
	if speedProxyURL != nil && strings.EqualFold(speedProxyURL.Scheme, "https") {
		baseDialContext := transport.DialContext
		transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid address format: %w", err)
			}
			conn, err := baseDialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}

			var cfg *tls.Config
			if proxyDialAddrs[hostPortKey(host, port)] {
				// http.Transport speaks HTTP/1.1 to proxies; never negotiate h2 here.
				cfg = &tls.Config{
					ServerName:         host,
					RootCAs:            tlsClientConfig.RootCAs,
					InsecureSkipVerify: insecureSkipVerify,
					NextProtos:         []string{"http/1.1"},
				}
			} else {
				// Per-request proxy bypass: use HTTP/1.1 with the origin SNI override
				// rather than forcing ALPN over http.Transport's TLS settings.
				serverName := tlsClientConfig.ServerName
				if serverName == "" {
					serverName = host
				}
				cfg = &tls.Config{
					ServerName:         serverName,
					RootCAs:            tlsClientConfig.RootCAs,
					InsecureSkipVerify: insecureSkipVerify,
					NextProtos:         []string{"http/1.1"},
				}
			}

			tlsConn := tls.Client(conn, cfg)
			handshakeCtx, cancel := context.WithTimeout(ctx, tlsHandshakeTimeout)
			err = tlsConn.HandshakeContext(handshakeCtx)
			cancel()
			if err != nil {
				conn.Close()
				return nil, err
			}
			return tlsConn, nil
		}
	}

	return &http.Client{
		Transport: &BrowserTransport{
			Transport:     transport,
			OriginIP:      originIP,
			RewriteOrigin: originIP != "" && speedProxyURL != nil,
		},
		Timeout:       30 * time.Second,
		CheckRedirect: sameHostRedirectPolicy,
	}, nil
}

// ResolveHost resolves a hostname using the same DoH/system/direct-DNS fallback chain
// used by the main HTTP client.
func ResolveHost(ctx context.Context, host string, ipv4Only, ipv6Only bool, insecureSkipVerify bool, rootCAs *x509.CertPool, interfaceName string) ([]net.IP, error) {
	var local *localAddrs
	if interfaceName != "" {
		resolved, err := getLocalAddrs(interfaceName, false, false)
		if err != nil {
			return nil, err
		}
		local = resolved
	}
	return resolveHost(ctx, host, ipv4Only, ipv6Only, insecureSkipVerify, rootCAs, local, false)
}

func resolveHost(ctx context.Context, host string, ipv4Only, ipv6Only bool, insecureSkipVerify bool, rootCAs *x509.CertPool, local *localAddrs, systemOnly bool) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsUnspecified() || ip.IsMulticast() {
			return nil, fmt.Errorf("unusable target IP %s", host)
		}
		isIPv4 := ip.To4() != nil
		if ipv4Only && !isIPv4 {
			return nil, fmt.Errorf("IP %s is not IPv4", host)
		}
		if ipv6Only && isIPv4 {
			return nil, fmt.Errorf("IP %s is not IPv6", host)
		}
		return []net.IP{ip}, nil
	}

	if systemOnly {
		// Proxy hostnames belong to the local/system resolver (/etc/hosts, corp
		// DNS, mDNS); never leak them to public DoH or direct UDP resolvers.
		ips, err := resolveWithSystem(ctx, host, ipv4Only, ipv6Only, local, true)
		if err != nil {
			return nil, fmt.Errorf("system DNS failed for %s: %w", host, err)
		}
		return ips, nil
	}

	attempts := []struct {
		label string
		run   func(context.Context) ([]net.IP, error)
	}{
		{"DoH", func(ctx context.Context) ([]net.IP, error) {
			return resolveWithDoH(ctx, host, ipv4Only, ipv6Only, insecureSkipVerify, rootCAs, local)
		}},
		{"system DNS", func(ctx context.Context) ([]net.IP, error) {
			return resolveWithSystem(ctx, host, ipv4Only, ipv6Only, local, false)
		}},
		{"direct DNS", func(ctx context.Context) ([]net.IP, error) {
			return resolveWithDirectDNS(ctx, host, ipv4Only, ipv6Only, local)
		}},
	}

	var lastErr error
	for _, a := range attempts {
		ips, err := a.run(ctx)
		if err == nil && len(ips) > 0 {
			return ips, nil
		}
		if err == nil {
			err = errors.New("no usable IPs returned")
		}
		wrapped := fmt.Errorf("%s failed: %w", a.label, err)
		if lastErr == nil {
			lastErr = wrapped
		} else {
			lastErr = fmt.Errorf("%w; %w", lastErr, wrapped)
		}
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("all resolution methods failed")
	}
	return nil, fmt.Errorf("all resolution methods failed for %s: %w", host, lastErr)
}

// newSourceBoundDialer binds both interface (where supported) and the local
// source IP of matching family. LocalAddr works on non-Linux platforms too, where
// SO_BINDTODEVICE is a no-op. UDP and TCP require their matching Addr types.
func newSourceBoundDialer(local *localAddrs, remoteAddr, network string, timeout time.Duration) (*net.Dialer, error) {
	d := &net.Dialer{Timeout: timeout}
	if local == nil {
		return d, nil
	}
	if local.interfaceName != "" {
		ifaceName := local.interfaceName
		d.Control = func(network, address string, c syscall.RawConn) error {
			return BindSocketToDevice(network, address, ifaceName, c)
		}
	}
	if !local.hasAny() {
		return d, nil
	}

	var remoteIP net.IP
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		remoteIP = net.ParseIP(host)
	}
	localAddr := local.addrForIP(remoteIP)
	if localAddr == nil {
		if remoteIP != nil {
			return nil, fmt.Errorf("no bound source address matching family of %s", remoteAddr)
		}
		localAddr = local.singleAddr()
		if localAddr == nil {
			return nil, fmt.Errorf("no bound source address for %s", remoteAddr)
		}
	}

	if strings.HasPrefix(network, "udp") {
		d.LocalAddr = &net.UDPAddr{IP: localAddr.IP, Zone: localAddr.Zone}
	} else {
		d.LocalAddr = &net.TCPAddr{IP: localAddr.IP, Zone: localAddr.Zone}
	}
	return d, nil
}

func resolveWithSystem(ctx context.Context, host string, ipv4Only, ipv6Only bool, local *localAddrs, allowLoopback bool) ([]net.IP, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, systemLookupTimeout)
	defer cancel()

	resolver := net.Resolver{}
	if local != nil && (local.hasAny() || local.getInterfaceName() != "") {
		resolver.PreferGo = true
		resolver.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			d, err := newSourceBoundDialer(local, address, network, 5*time.Second)
			if err != nil {
				return nil, err
			}
			return d.DialContext(ctx, network, address)
		}
	}

	ipAddrs, err := resolver.LookupIPAddr(lookupCtx, host)
	if err != nil {
		return nil, err
	}

	ips := make([]net.IP, 0, len(ipAddrs))
	seen := make(map[string]struct{}, len(ipAddrs))
	for _, ipAddr := range ipAddrs {
		if !usableResolvedIP(ipAddr.IP, allowLoopback) {
			continue
		}
		isIPv4 := ipAddr.IP.To4() != nil
		if (ipv4Only && !isIPv4) || (ipv6Only && isIPv4) {
			continue
		}
		key := ipAddr.IP.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		ips = append(ips, ipAddr.IP)
	}
	if len(ips) == 0 {
		return nil, errors.New("no usable IPs returned by system resolver")
	}
	return ips, nil
}

func dnsQueryTypes(ipv4Only, ipv6Only bool) []uint16 {
	switch {
	case ipv4Only && !ipv6Only:
		return []uint16{dns.TypeA}
	case ipv6Only && !ipv4Only:
		return []uint16{dns.TypeAAAA}
	default:
		return []uint16{dns.TypeA, dns.TypeAAAA}
	}
}

func answerIPs(msg *dns.Msg, qtype uint16, allowLoopback bool) []net.IP {
	var ips []net.IP
	seen := make(map[string]struct{})
	for _, ans := range msg.Answer {
		var ip net.IP
		switch a := ans.(type) {
		case *dns.A:
			if qtype != dns.TypeA {
				continue
			}
			ip = a.A
		case *dns.AAAA:
			if qtype != dns.TypeAAAA {
				continue
			}
			ip = a.AAAA
		default:
			continue
		}
		if !usableResolvedIP(ip, allowLoopback) {
			continue
		}
		key := ip.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		ips = append(ips, ip)
	}
	return ips
}

// raceDNSServers queries all candidate servers concurrently for one query type
// and returns on the first usable address, not the first empty NOERROR answer.
// The result channel is buffered so canceled losers never block on exit.
func raceDNSServers(ctx context.Context, count int, query func(context.Context, int) ([]net.IP, error)) ([]net.IP, error) {
	if count == 0 {
		return nil, errors.New("no reachable DNS servers")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		ips []net.IP
		err error
	}
	ch := make(chan result, count)
	for i := range count {
		go func(i int) {
			ips, err := query(ctx, i)
			ch <- result{ips: ips, err: err}
		}(i)
	}

	var lastErr error
	for remaining := count; remaining > 0; remaining-- {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-ch:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if r.err == nil && len(r.ips) > 0 {
				return r.ips, nil
			}
			if r.err != nil {
				lastErr = r.err
			}
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no usable DNS answers")
	}
	return nil, lastErr
}

// combineDNSFamilies queries A and AAAA concurrently and returns the union of
// answers found. Once one family yields IPs, a short grace window bounds how long
// a dead/blackholed second family can delay returning the working family. Its own
// timeout still returns collected IPs; parent cancellation or deadline wins.
func combineDNSFamilies(ctx context.Context, timeout time.Duration, queryTypes []uint16, queryType func(context.Context, uint16) ([]net.IP, error)) ([]net.IP, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type familyResult struct {
		ips []net.IP
		err error
	}
	ch := make(chan familyResult, len(queryTypes))
	for _, qt := range queryTypes {
		go func(qt uint16) {
			ips, err := queryType(lookupCtx, qt)
			ch <- familyResult{ips: ips, err: err}
		}(qt)
	}

	var (
		ips       []net.IP
		seen      = make(map[string]struct{})
		lastErr   error
		remaining = len(queryTypes)
		grace     *time.Timer
		graceC    <-chan time.Time
	)
	defer func() {
		if grace != nil {
			grace.Stop()
		}
	}()

loop:
	for remaining > 0 {
		select {
		case <-lookupCtx.Done():
			break loop
		case <-graceC:
			break loop
		case r := <-ch:
			remaining--
			if r.err != nil {
				lastErr = r.err
			}
			for _, ip := range r.ips {
				key := ip.String()
				if _, ok := seen[key]; !ok {
					seen[key] = struct{}{}
					ips = append(ips, ip)
				}
			}
			if len(ips) > 0 && grace == nil && remaining > 0 {
				grace = time.NewTimer(familyGraceTimeout)
				graceC = grace.C
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ips) > 0 {
		return ips, nil
	}
	if err := lookupCtx.Err(); err != nil {
		return nil, err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("no usable IPs resolved")
}

type dohServer struct {
	address string
	sni     string
	isV4    bool
}

var dohServers = []dohServer{
	{"1.1.1.1:443", "cloudflare-dns.com", true},
	{"1.0.0.1:443", "cloudflare-dns.com", true},
	{"8.8.8.8:443", "dns.google", true},
	{"8.8.4.4:443", "dns.google", true},
	{"9.9.9.9:443", "dns.quad9.net", true},
	{"[2606:4700:4700::1111]:443", "cloudflare-dns.com", false},
	{"[2606:4700:4700::1001]:443", "cloudflare-dns.com", false},
	{"[2001:4860:4860::8888]:443", "dns.google", false},
	{"[2001:4860:4860::8844]:443", "dns.google", false},
	{"[2620:fe::fe]:443", "dns.quad9.net", false},
}

func serverMatchesLocalSource(local *localAddrs, isV4 bool) bool {
	if local == nil || !local.hasAny() {
		return true
	}
	if isV4 {
		return local.hasIPv4()
	}
	return local.hasIPv6()
}

func resolveWithDoH(ctx context.Context, host string, ipv4Only, ipv6Only bool, insecureSkipVerify bool, rootCAs *x509.CertPool, local *localAddrs) ([]net.IP, error) {
	servers := make([]dohServer, 0, len(dohServers))
	for _, s := range dohServers {
		if (ipv4Only && !s.isV4) || (ipv6Only && s.isV4) {
			continue
		}
		if serverMatchesLocalSource(local, s.isV4) {
			servers = append(servers, s)
		}
	}
	if len(servers) == 0 {
		return nil, errors.New("no reachable DoH servers for source binding")
	}
	rand.Shuffle(len(servers), func(i, j int) {
		servers[i], servers[j] = servers[j], servers[i]
	})

	if rootCAs == nil && !insecureSkipVerify {
		rootCAs = defaultRootCAs()
	}
	queryTypes := dnsQueryTypes(ipv4Only, ipv6Only)
	ips, err := combineDNSFamilies(ctx, dohLookupTimeout, queryTypes, func(qctx context.Context, qtype uint16) ([]net.IP, error) {
		m := new(dns.Msg)
		m.SetQuestion(dns.Fqdn(host), qtype)
		m.RecursionDesired = true
		msg, err := m.Pack()
		if err != nil {
			return nil, err
		}
		b64 := base64.RawURLEncoding.EncodeToString(msg)
		queryID := m.Id

		return raceDNSServers(qctx, len(servers), func(sctx context.Context, idx int) ([]net.IP, error) {
			server := servers[idx]
			serverNetwork := "tcp4"
			if !server.isV4 {
				serverNetwork = "tcp6"
			}
			dialer, err := newSourceBoundDialer(local, server.address, "tcp", 4*time.Second)
			if err != nil {
				return nil, err
			}
			dohTransport := &http.Transport{
				// DoH is a direct bootstrap resolver: never use HTTP(S)_PROXY.
				Proxy: nil,
				TLSClientConfig: &tls.Config{
					ServerName:         server.sni,
					RootCAs:            rootCAs,
					InsecureSkipVerify: insecureSkipVerify,
					NextProtos:         []string{"http/1.1"},
				},
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					// Pin TCP to the server IP literal; never resolve SNI.
					return dialer.DialContext(ctx, serverNetwork, server.address)
				},
				DisableKeepAlives:   true,
				ForceAttemptHTTP2:   false,
				TLSHandshakeTimeout: 5 * time.Second,
			}
			defer dohTransport.CloseIdleConnections()

			dohClient := &http.Client{Transport: dohTransport}
			reqCtx, reqCancel := context.WithTimeout(sctx, 6*time.Second)
			defer reqCancel()

			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "https://"+server.sni+"/dns-query?dns="+b64, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Accept", "application/dns-message")

			resp, err := dohClient.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("DoH server returned status %d", resp.StatusCode)
			}

			body, err := io.ReadAll(io.LimitReader(resp.Body, maxDoHResponseSize+1))
			if err != nil {
				return nil, err
			}
			if len(body) > maxDoHResponseSize {
				return nil, errors.New("DoH response exceeds maximum DNS message size")
			}

			response := new(dns.Msg)
			if err := response.Unpack(body); err != nil {
				return nil, err
			}
			if response.Id != queryID {
				return nil, errors.New("DoH response ID mismatch")
			}
			if response.Rcode != dns.RcodeSuccess {
				return nil, fmt.Errorf("DoH response Rcode %d", response.Rcode)
			}
			return answerIPs(response, qtype, false), nil
		})
	})
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("no usable IPs resolved via DoH")
	}
	return ips, nil
}

type directDNSServer struct {
	address string
	isV4    bool
}

var directDNSServers = []directDNSServer{
	{"1.1.1.1:53", true},
	{"8.8.8.8:53", true},
	{"9.9.9.9:53", true},
	{"[2606:4700:4700::1111]:53", false},
}

func resolveWithDirectDNS(ctx context.Context, host string, ipv4Only, ipv6Only bool, local *localAddrs) ([]net.IP, error) {
	servers := make([]directDNSServer, 0, len(directDNSServers))
	for _, s := range directDNSServers {
		if (ipv4Only && !s.isV4) || (ipv6Only && s.isV4) {
			continue
		}
		if serverMatchesLocalSource(local, s.isV4) {
			servers = append(servers, s)
		}
	}
	if len(servers) == 0 {
		return nil, errors.New("no reachable direct DNS servers for source binding")
	}
	rand.Shuffle(len(servers), func(i, j int) {
		servers[i], servers[j] = servers[j], servers[i]
	})

	queryTypes := dnsQueryTypes(ipv4Only, ipv6Only)
	ips, err := combineDNSFamilies(ctx, directDNSLookupTimeout, queryTypes, func(qctx context.Context, qtype uint16) ([]net.IP, error) {
		m := new(dns.Msg)
		m.SetQuestion(dns.Fqdn(host), qtype)
		m.RecursionDesired = true
		m.SetEdns0(dns.DefaultMsgSize, false)

		return raceDNSServers(qctx, len(servers), func(sctx context.Context, idx int) ([]net.IP, error) {
			server := servers[idx]
			network := "udp4"
			if !server.isV4 {
				network = "udp6"
			}
			dialer, err := newSourceBoundDialer(local, server.address, network, 2*time.Second)
			if err != nil {
				return nil, err
			}
			client := &dns.Client{
				Net:     network,
				Timeout: 3 * time.Second,
				UDPSize: dns.DefaultMsgSize,
				Dialer:  dialer,
			}
			conn, err := client.DialContext(sctx, server.address)
			if err != nil {
				return nil, err
			}
			defer conn.Close()

			// miekg/dns only sets socket deadlines and does not interrupt ReadMsg
			// on ctx cancellation. Close loser conns so they exit immediately.
			stop := context.AfterFunc(sctx, func() {
				_ = conn.Close()
			})
			defer stop()

			response, _, err := client.ExchangeWithConnContext(sctx, m.Copy(), conn)
			if err != nil {
				return nil, err
			}
			if response == nil || response.Rcode != dns.RcodeSuccess {
				return nil, errors.New("direct DNS non-success response")
			}
			return answerIPs(response, qtype, false), nil
		})
	})
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("no usable IPs resolved via direct DNS")
	}
	return ips, nil
}
