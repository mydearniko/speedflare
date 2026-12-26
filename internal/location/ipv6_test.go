package location

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIPv6ProbeRangesAreNarrowAndNumerous(t *testing.T) {
	if len(ipv6ProbeRanges) < 100 {
		t.Fatalf("expected at least 100 active IPv6 probe ranges, got %d", len(ipv6ProbeRanges))
	}

	cloudflareAllocations := parseNetworks(t, []string{
		"2400:cb00::/32",
		"2405:b500::/32",
		"2405:8100::/32",
		"2606:4700::/32",
		"2803:f800::/32",
		"2a06:98c0::/29",
		"2c0f:f248::/32",
	})
	seen := make(map[string]struct{}, len(ipv6ProbeRanges))
	for _, cidr := range ipv6ProbeRanges {
		ip, network, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatalf("invalid probe range %q: %v", cidr, err)
		}
		if ip.To4() != nil {
			t.Fatalf("IPv4 range present in IPv6 probes: %q", cidr)
		}
		ones, bits := network.Mask.Size()
		if ones != 48 || bits != 128 {
			t.Fatalf("probe range must be a bounded IPv6 /48, got %q", cidr)
		}
		if !containedByAny(ip, cloudflareAllocations) {
			t.Fatalf("probe range is outside Cloudflare's published allocations: %q", cidr)
		}
		if _, exists := seen[network.String()]; exists {
			t.Fatalf("duplicate IPv6 probe range %q", cidr)
		}
		seen[network.String()] = struct{}{}
	}
}

func parseNetworks(t *testing.T, cidrs []string) []*net.IPNet {
	t.Helper()
	networks := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatalf("invalid test network %q: %v", cidr, err)
		}
		networks = append(networks, network)
	}
	return networks
}

func containedByAny(ip net.IP, networks []*net.IPNet) bool {
	for _, network := range networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func TestGenerateIPv6ProbeTargetsIncludesSeedsAndSamplesEveryRange(t *testing.T) {
	ranges := []string{
		"2606:4700:7::/48",
		"2a06:98c1:58::/48",
	}
	seeds := []string{
		"2606:4700:7::da",
		"2606:4700:7::da",
		"192.0.2.1",
	}

	targets, err := generateIPv6ProbeTargets(ranges, seeds, 4)
	if err != nil {
		t.Fatalf("generateIPv6ProbeTargets returned error: %v", err)
	}
	if len(targets) != 8 {
		t.Fatalf("target count mismatch: got %d want 8", len(targets))
	}
	if targets[0] != "2606:4700:7::da" {
		t.Fatalf("expected validated seed first, got %q", targets[0])
	}
	if _, ok := sliceToSet(targets)["2a06:98c1:58::6810:b001"]; !ok {
		t.Fatal("expected an IPv4-embedded CDN target in the second range")
	}

	counts := make([]int, len(ranges))
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		ip := net.ParseIP(target)
		if ip == nil || ip.To4() != nil {
			t.Fatalf("generated non-IPv6 target %q", target)
		}
		if _, exists := seen[target]; exists {
			t.Fatalf("duplicate target %q", target)
		}
		seen[target] = struct{}{}

		for i, cidr := range ranges {
			_, network, _ := net.ParseCIDR(cidr)
			if network.Contains(ip) {
				counts[i]++
				break
			}
		}
	}
	if counts[0] != 4 || counts[1] != 4 {
		t.Fatalf("unexpected per-range target counts: got %v want [4 4]", counts)
	}
}

func sliceToSet(values []string) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		set[value] = struct{}{}
	}
	return set
}

func TestGenerateRandomIPv6sHonorsPrefix(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	ips, err := generateRandomIPv6s("2606:4700:3039::/64", 20, rng)
	if err != nil {
		t.Fatalf("generateRandomIPv6s returned error: %v", err)
	}
	_, network, _ := net.ParseCIDR("2606:4700:3039::/64")
	for _, ip := range ips {
		if !network.Contains(ip) {
			t.Fatalf("generated address %s is outside %s", ip, network)
		}
	}
}

func TestGenerateRandomIPv6sRejectsIPv4Range(t *testing.T) {
	_, err := generateRandomIPv6s("192.0.2.0/24", 1, rand.New(rand.NewSource(1)))
	if err == nil {
		t.Fatal("expected IPv4 range error, got nil")
	}
}

func TestProbeColoTargetsKeepsOneWorkingIPPerColo(t *testing.T) {
	targets := []string{"2001:db8::1", "2001:db8::2", "2001:db8::3", "2001:db8::4"}
	probe := func(ip string, opts ProbeOptions) (string, error) {
		if opts.InterfaceOrIP != "eth-test" {
			t.Errorf("interface mismatch: got %q", opts.InterfaceOrIP)
		}
		switch ip {
		case "2001:db8::1", "2001:db8::2":
			return "FRA", nil
		case "2001:db8::3":
			return "AMS", nil
		default:
			return "", errors.New("unreachable")
		}
	}

	got := probeColoTargets(targets, ProbeOptions{InterfaceOrIP: "eth-test"}, 2, probe)
	if len(got) != 2 {
		t.Fatalf("colo count mismatch: got %d want 2 (%v)", len(got), got)
	}
	if got["FRA"] != "2001:db8::1" && got["FRA"] != "2001:db8::2" {
		t.Fatalf("unexpected FRA target: %q", got["FRA"])
	}
	if got["AMS"] != "2001:db8::3" {
		t.Fatalf("unexpected AMS target: %q", got["AMS"])
	}
}

func TestUseLocalIPv6SeedsAvoidsDNSLeak(t *testing.T) {
	proxyURL := &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
	cases := []struct {
		name string
		opts ProbeOptions
		want bool
	}{
		{name: "unproxied and unbound", opts: ProbeOptions{}, want: true},
		{name: "proxy set", opts: ProbeOptions{ProxyURL: proxyURL}, want: false},
		{name: "source IP set", opts: ProbeOptions{InterfaceOrIP: "2001:db8::10"}, want: false},
		{name: "IPv4 source IP set", opts: ProbeOptions{InterfaceOrIP: "192.0.2.10"}, want: false},
		{name: "interface set", opts: ProbeOptions{InterfaceOrIP: "eth-test"}, want: false},
		{name: "proxy and interface set", opts: ProbeOptions{ProxyURL: proxyURL, InterfaceOrIP: "eth-test"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := useLocalIPv6Seeds(tc.opts); got != tc.want {
				t.Fatalf("useLocalIPv6Seeds() = %v, want %v", got, tc.want)
			}
		})
	}

	// Exercise target generation on the proxy/source-bound path (no local DNS).
	for _, opts := range []ProbeOptions{
		{ProxyURL: proxyURL},
		{InterfaceOrIP: "eth-test"},
	} {
		targets, err := ipv6ProbeTargets(opts)
		if err != nil {
			t.Fatalf("ipv6ProbeTargets returned error: %v", err)
		}
		maxTargets := len(ipv6ProbeRanges)*ipv6ProbeCountPerRange + len(ipv6ProbeSeedIPs)
		if len(targets) == 0 || len(targets) > maxTargets {
			t.Fatalf("unexpected IPv6 target count: got %d (max %d)", len(targets), maxTargets)
		}
		set := sliceToSet(targets)
		if len(set) != len(targets) {
			t.Fatalf("duplicate IPv6 targets generated: %d unique of %d", len(set), len(targets))
		}
		for _, seed := range ipv6ProbeSeedIPs {
			if _, ok := set[seed]; !ok {
				t.Fatalf("missing static IPv6 seed %s", seed)
			}
		}
		for _, target := range targets {
			ip := net.ParseIP(target)
			if ip == nil || ip.To4() != nil {
				t.Fatalf("non-IPv6 probe target %q", target)
			}
		}
	}
}

func TestProbeSingleIPSourceFamilyValidation(t *testing.T) {
	// Mismatched direct source/target families must be rejected before any dial.
	if _, err := probeSingleIP("2606:4700:7::da", ProbeOptions{InterfaceOrIP: "192.0.2.10"}); err == nil {
		t.Fatal("expected error for IPv4 source with IPv6 direct target")
	}
	if _, err := probeSingleIP("162.159.128.1", ProbeOptions{InterfaceOrIP: "2001:db8::10"}); err == nil {
		t.Fatal("expected error for IPv6 source with IPv4 direct target")
	}
	if _, err := probeSingleIP("not-an-ip", ProbeOptions{}); err == nil {
		t.Fatal("expected error for invalid probe IP")
	}
}

type localConnectProxy struct {
	proxyURL     *url.URL
	requests     atomic.Int32
	connectAddrs chan string
	proxyAuths   chan string
	proxySNIs    chan string
}

func startLocalConnectProxy(t *testing.T, tlsProxy bool, upstreamAddr string) *localConnectProxy {
	t.Helper()

	h := &localConnectProxy{
		connectAddrs: make(chan string, 32),
		proxyAuths:   make(chan string, 32),
		proxySNIs:    make(chan string, 32),
	}

	proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests.Add(1)
		auth := r.Header.Get("Proxy-Authorization")
		sni := ""
		if r.TLS != nil {
			sni = r.TLS.ServerName
		}
		h.proxyAuths <- auth
		h.proxySNIs <- sni

		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		h.connectAddrs <- r.Host

		upstream, err := net.DialTimeout("tcp", upstreamAddr, 2*time.Second)
		if err != nil {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			upstream.Close()
			http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
			return
		}
		downstream, buffered, err := hijacker.Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		_, _ = buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = buffered.Flush()

		go func() {
			_, _ = io.Copy(upstream, downstream)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(downstream, upstream)
		_ = downstream.Close()
	})

	var proxy *httptest.Server
	if tlsProxy {
		proxy = httptest.NewTLSServer(proxyHandler)
	} else {
		proxy = httptest.NewServer(proxyHandler)
	}
	t.Cleanup(proxy.Close)

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	if tlsProxy {
		_, port, err := net.SplitHostPort(proxyURL.Host)
		if err != nil {
			t.Fatalf("split proxy host: %v", err)
		}
		proxyURL.Host = net.JoinHostPort("localhost", port)
	}
	h.proxyURL = proxyURL
	return h
}

func TestProbeSingleIPv6ThroughConnectProxy(t *testing.T) {
	for _, tt := range []struct {
		name      string
		tlsProxy  bool
		withCreds bool
	}{
		{name: "HTTP"},
		{name: "HTTPS", tlsProxy: true},
		{name: "HTTP with credentials", withCreds: true},
		{name: "HTTPS with credentials", tlsProxy: true, withCreds: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testProbeSingleIPv6ThroughConnectProxy(t, tt.tlsProxy, tt.withCreds)
		})
	}
}

func testProbeSingleIPv6ThroughConnectProxy(t *testing.T, tlsProxy, withCreds bool) {
	t.Helper()

	originRequests := atomic.Int32{}
	originErrs := make(chan error, 16)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originRequests.Add(1)
		if got, want := r.Host, "speed.cloudflare.com"; got != want {
			originErrs <- fmt.Errorf("HTTP host mismatch: got %q want %q", got, want)
		}
		if r.TLS == nil || r.TLS.ServerName != "speed.cloudflare.com" {
			originErrs <- fmt.Errorf("TLS server name mismatch: got %#v", r.TLS)
		}
		if r.URL.Path != "/cdn-cgi/trace" {
			originErrs <- fmt.Errorf("path mismatch: got %q", r.URL.Path)
		}
		fmt.Fprintln(w, "colo=FRA")
	}))
	t.Cleanup(origin.Close)

	h := startLocalConnectProxy(t, tlsProxy, origin.Listener.Addr().String())
	opts := ProbeOptions{ProxyURL: h.proxyURL, Insecure: true}
	wantAuth := ""
	if withCreds {
		user, pass := "probe-user", "silent-secret"
		u := *h.proxyURL
		u.User = url.UserPassword(user, pass)
		opts.ProxyURL = &u
		wantAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}

	colo, err := probeSingleIP("2001:db8::1234", opts)
	if err != nil {
		t.Fatalf("probeSingleIP returned error: %v", err)
	}
	if colo != "FRA" {
		t.Fatalf("colo mismatch: got %q want FRA", colo)
	}
	if got := <-h.connectAddrs; got != "[2001:db8::1234]:443" {
		t.Fatalf("CONNECT target mismatch: got %q want [2001:db8::1234]:443", got)
	}
	if got := <-h.proxyAuths; got != wantAuth {
		t.Fatalf("Proxy-Authorization mismatch: got %q want %q", got, wantAuth)
	}
	if tlsProxy {
		if got := <-h.proxySNIs; got != "localhost" {
			t.Fatalf("proxy TLS SNI mismatch: got %q want localhost", got)
		}
	}
	select {
	case err := <-originErrs:
		t.Fatal(err)
	default:
	}
	if originRequests.Load() != 1 {
		t.Fatalf("expected 1 origin request, got %d", originRequests.Load())
	}
}

func TestProbeSingleIPVerifiesCertificatesUnlessInsecure(t *testing.T) {
	t.Run("origin certificate verified through proxy", func(t *testing.T) {
		originRequests := atomic.Int32{}
		origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			originRequests.Add(1)
			fmt.Fprintln(w, "colo=FRA")
		}))
		t.Cleanup(origin.Close)

		h := startLocalConnectProxy(t, false, origin.Listener.Addr().String())

		_, err := probeSingleIP("2001:db8::1234", ProbeOptions{ProxyURL: h.proxyURL, Insecure: false})
		if err == nil {
			t.Fatal("expected self-signed origin certificate to be rejected when Insecure=false")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "certificate") {
			t.Fatalf("expected certificate verification error, got: %v", err)
		}
		if originRequests.Load() != 0 {
			t.Fatalf("origin HTTP handler reached despite failed TLS verification (%d requests)", originRequests.Load())
		}

		colo, err := probeSingleIP("2001:db8::1234", ProbeOptions{ProxyURL: h.proxyURL, Insecure: true})
		if err != nil || colo != "FRA" {
			t.Fatalf("expected success with Insecure=true, got colo=%q err=%v", colo, err)
		}
	})

	t.Run("HTTPS proxy certificate verified before CONNECT", func(t *testing.T) {
		originRequests := atomic.Int32{}
		origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			originRequests.Add(1)
			fmt.Fprintln(w, "colo=FRA")
		}))
		t.Cleanup(origin.Close)

		h := startLocalConnectProxy(t, true, origin.Listener.Addr().String())

		_, err := probeSingleIP("2001:db8::1234", ProbeOptions{ProxyURL: h.proxyURL, Insecure: false})
		if err == nil {
			t.Fatal("expected self-signed HTTPS proxy certificate to be rejected when Insecure=false")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "certificate") {
			t.Fatalf("expected proxy certificate verification error, got: %v", err)
		}
		if h.requests.Load() != 0 {
			t.Fatalf("proxy received HTTP requests despite failed proxy TLS verification: %d", h.requests.Load())
		}
		if originRequests.Load() != 0 {
			t.Fatalf("origin reached despite failed proxy TLS verification: %d", originRequests.Load())
		}

		colo, err := probeSingleIP("2001:db8::1234", ProbeOptions{ProxyURL: h.proxyURL, Insecure: true})
		if err != nil || colo != "FRA" {
			t.Fatalf("expected success with Insecure=true, got colo=%q err=%v", colo, err)
		}
	})
}

func TestProbeSingleIPProxyCredentialsNeverLeak(t *testing.T) {
	password := "top-secret-password-123"
	for _, scheme := range []string{"http", "https", "ftp"} {
		proxyURL := &url.URL{
			Scheme: scheme,
			Host:   "127.0.0.1:1",
			User:   url.UserPassword("alice", password),
		}
		_, err := probeSingleIP("2001:db8::1234", ProbeOptions{ProxyURL: proxyURL, Insecure: false})
		if err == nil {
			t.Fatalf("expected probe failure through unreachable/invalid proxy (%s)", scheme)
		}
		if strings.Contains(err.Error(), password) {
			t.Fatalf("proxy password leaked in error: %v", err)
		}
	}
}

func TestProbeSingleIPDirectLocalTLSAndRedirects(t *testing.T) {
	var serveRedirect atomic.Bool
	originRequests := atomic.Int32{}
	originErrs := make(chan error, 16)

	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originRequests.Add(1)
		if r.Host != "speed.cloudflare.com" {
			originErrs <- fmt.Errorf("unexpected Host header: %q", r.Host)
		}
		if r.TLS == nil || r.TLS.ServerName != "speed.cloudflare.com" {
			originErrs <- fmt.Errorf("unexpected origin SNI: %#v", r.TLS)
		}
		if serveRedirect.Load() {
			w.Header().Set("Location", "https://speed.cloudflare.com/other")
			w.WriteHeader(http.StatusFound)
			return
		}
		fmt.Fprintln(w, "ip=203.0.113.4\ncolo=SJC")
	}))
	_ = origin.Listener.Close()
	ln, err := net.Listen("tcp4", "127.0.0.1:443")
	if err != nil {
		origin.Close()
		t.Skipf("cannot bind local 127.0.0.1:443 for direct probe test: %v", err)
	}
	origin.Listener = ln
	origin.StartTLS()
	t.Cleanup(origin.Close)

	// Environment proxies must not divert a direct probe.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")

	colo, err := probeSingleIP("127.0.0.1", ProbeOptions{Insecure: true})
	if err != nil || colo != "SJC" {
		t.Fatalf("direct probe failed: colo=%q err=%v", colo, err)
	}

	colo, err = probeSingleIP("127.0.0.1", ProbeOptions{InterfaceOrIP: "127.0.0.1", Insecure: true})
	if err != nil || colo != "SJC" {
		t.Fatalf("source-bound direct probe failed: colo=%q err=%v", colo, err)
	}

	if _, err := probeSingleIP("127.0.0.1", ProbeOptions{Insecure: false}); err == nil {
		t.Fatal("expected direct probe with Insecure=false to reject self-signed cert")
	} else if !strings.Contains(strings.ToLower(err.Error()), "certificate") {
		t.Fatalf("expected certificate verification error, got: %v", err)
	}

	select {
	case err := <-originErrs:
		t.Fatal(err)
	default:
	}

	before := originRequests.Load()
	serveRedirect.Store(true)
	if _, err := probeSingleIP("127.0.0.1", ProbeOptions{Insecure: true}); err == nil {
		t.Fatal("expected probe redirect (302) to be rejected")
	}
	if after := originRequests.Load(); after != before+1 {
		t.Fatalf("probe followed redirect: origin received %d requests, expected %d", after, before+1)
	}
}
