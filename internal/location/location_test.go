package location

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mydearniko/speedflare/internal/data"
)

func TestResolveDisplayReferenceUsesCountryAverageWhenGeoIPMissing(t *testing.T) {
	locs := []data.Location{
		{IATA: "PRG", CCA2: "CZ", Lat: 50.0755, Lon: 14.4378},
		{IATA: "BRQ", CCA2: "CZ", Lat: 49.1951, Lon: 16.6068},
		{IATA: "FRA", CCA2: "DE", Lat: 50.1109, Lon: 8.6821},
	}

	lat, lon, ok := resolveDisplayReference(0, 0, "CZ", locs)
	if !ok {
		t.Fatal("expected a country-based fallback reference")
	}

	if math.Abs(lat-49.6353) > 0.0001 {
		t.Fatalf("unexpected latitude: got %.4f want %.4f", lat, 49.6353)
	}
	if math.Abs(lon-15.5223) > 0.0001 {
		t.Fatalf("unexpected longitude: got %.4f want %.4f", lon, 15.5223)
	}
}

func TestBuildServerChoicesUsesCountryEstimateForDisplayedDistance(t *testing.T) {
	locs := []data.Location{
		{IATA: "PRG", City: "Prague", CCA2: "CZ", Lat: 50.0755, Lon: 14.4378},
		{IATA: "FRA", City: "Frankfurt-am-Main", CCA2: "DE", Lat: 50.1109, Lon: 8.6821},
		{IATA: "VIE", City: "Vienna", CCA2: "AT", Lat: 48.2082, Lon: 16.3738},
	}
	uniqueColos := map[string]string{
		"PRG": "162.159.135.177",
		"FRA": "162.159.137.155",
		"VIE": "162.159.128.106",
	}

	servers := buildServerChoices(uniqueColos, 0, 0, "FRA", "CZ", locs)
	if len(servers) != 3 {
		t.Fatalf("unexpected server count: got %d want 3", len(servers))
	}

	if servers[0].IATA != "PRG" {
		t.Fatalf("expected PRG to be the preferred server, got %s", servers[0].IATA)
	}
	if !servers[0].HasDistance {
		t.Fatal("expected displayed distances to use the country estimate")
	}

	var fra data.Server
	for _, server := range servers {
		if server.IATA == "FRA" {
			fra = server
			break
		}
	}

	if !fra.HasDistance {
		t.Fatal("expected Frankfurt to have a displayed distance")
	}
	if fra.Distance < 300 {
		t.Fatalf("expected Frankfurt distance to be based on the CZ estimate, got %.0f km", fra.Distance)
	}

	if servers[1].IATA != "VIE" || servers[2].IATA != "FRA" {
		t.Fatalf("expected distance ordering PRG, VIE, FRA; got %s, %s, %s", servers[0].IATA, servers[1].IATA, servers[2].IATA)
	}
}

func TestBuildServerChoicesKeepsColoFallbackInternalWhenCountryUnknown(t *testing.T) {
	locs := []data.Location{
		{IATA: "FRA", City: "Frankfurt-am-Main", CCA2: "DE", Lat: 50.1109, Lon: 8.6821},
		{IATA: "AMS", City: "Amsterdam", CCA2: "NL", Lat: 52.3676, Lon: 4.9041},
	}
	uniqueColos := map[string]string{
		"FRA": "162.159.137.155",
		"AMS": "162.159.138.12",
	}

	servers := buildServerChoices(uniqueColos, 0, 0, "FRA", "PL", locs)
	if len(servers) != 2 {
		t.Fatalf("unexpected server count: got %d want 2", len(servers))
	}

	if servers[0].IATA != "FRA" {
		t.Fatalf("expected current colo to win the last-resort sort, got %s", servers[0].IATA)
	}
	for _, server := range servers {
		if server.HasDistance {
			t.Fatalf("expected no displayed distance for %s without a country or GeoIP reference", server.IATA)
		}
	}
}

type metadataRoundTripFunc func(*http.Request) (*http.Response, error)

func (f metadataRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type metadataBody struct {
	reader io.Reader
	closed bool
}

func (b *metadataBody) Read(p []byte) (int, error) { return b.reader.Read(p) }
func (b *metadataBody) Close() error {
	b.closed = true
	return nil
}

func metadataTestClient(status int, body string, header http.Header) (*http.Client, *metadataBody, *int) {
	if header == nil {
		header = make(http.Header)
	}
	calls := 0
	rb := &metadataBody{reader: strings.NewReader(body)}
	hc := &http.Client{
		Transport: metadataRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: status,
				Header:     header,
				Body:       rb,
				Request:    req,
			}, nil
		}),
	}
	return hc, rb, &calls
}

func TestGetServerTraceHardening(t *testing.T) {
	t.Run("valid IPv4 and IPv6 without mutating caller client", func(t *testing.T) {
		for _, traceIP := range []string{"203.0.113.10", "2001:db8::42"} {
			hc, rb, calls := metadataTestClient(http.StatusOK, "ip="+traceIP+"\ncolo=FRA\nloc=DE\n", nil)
			sentinelCalls := 0
			hc.CheckRedirect = func(*http.Request, []*http.Request) error {
				sentinelCalls++
				return errors.New("sentinel redirect policy")
			}

			info, err := GetServerTrace(hc)
			if err != nil {
				t.Fatalf("GetServerTrace returned error: %v", err)
			}
			if info["ip"] != traceIP || info["colo"] != "FRA" {
				t.Fatalf("unexpected trace map: %v", info)
			}
			if !rb.closed {
				t.Fatal("trace response body was not closed")
			}
			if *calls != 1 {
				t.Fatalf("expected 1 request, got %d", *calls)
			}
			hc.CheckRedirect(nil, nil)
			if sentinelCalls != 1 {
				t.Fatal("GetServerTrace mutated caller's CheckRedirect")
			}
		}
	})

	t.Run("non-200 and redirects rejected without following", func(t *testing.T) {
		for _, status := range []int{http.StatusFound, http.StatusMovedPermanently, http.StatusForbidden, http.StatusInternalServerError} {
			header := http.Header{"Location": []string{"https://attacker.example/cdn-cgi/trace"}}
			hc, rb, calls := metadataTestClient(status, "ip=203.0.113.10\ncolo=FRA\n", header)
			if _, err := GetServerTrace(hc); err == nil {
				t.Fatalf("expected error for status %d", status)
			}
			if *calls != 1 {
				t.Fatalf("status %d followed redirect: got %d requests", status, *calls)
			}
			if !rb.closed {
				t.Fatalf("status %d response body not closed", status)
			}
		}
	})

	t.Run("size cap exact boundary", func(t *testing.T) {
		prefix := "ip=203.0.113.10\ncolo=FRA\n"
		if len(prefix) >= maxTraceBytes {
			t.Fatal("test prefix unexpectedly exceeds trace limit")
		}
		exact := prefix + strings.Repeat("#", maxTraceBytes-len(prefix))
		hc, _, _ := metadataTestClient(http.StatusOK, exact, nil)
		if _, err := GetServerTrace(hc); err != nil {
			t.Fatalf("exact %d-byte trace should be accepted, got %v", maxTraceBytes, err)
		}

		hcTooBig, rb, _ := metadataTestClient(http.StatusOK, exact+"\n", nil)
		if _, err := GetServerTrace(hcTooBig); err == nil {
			t.Fatal("oversized trace response should be rejected")
		}
		if !rb.closed {
			t.Fatal("oversized trace body not closed")
		}
	})

	t.Run("invalid IP or colo rejected", func(t *testing.T) {
		bodies := []string{
			"",
			"colo=FRA\n",
			"ip=999.999.1.1\ncolo=FRA\n",
			"ip=not-an-ip\ncolo=FRA\n",
			"ip=0.0.0.0\ncolo=FRA\n",
			"ip=::\ncolo=FRA\n",
			"ip=203.0.113.10\n",
			"ip=203.0.113.10\ncolo=fra\n",
			"ip=203.0.113.10\ncolo=FR\n",
			"ip=203.0.113.10\ncolo=FRA1\n",
			"ip=203.0.113.10\ncolo=F1A\n",
		}
		for _, body := range bodies {
			hc, rb, _ := metadataTestClient(http.StatusOK, body, nil)
			if _, err := GetServerTrace(hc); err == nil {
				t.Fatalf("expected invalid trace to be rejected: %q", body)
			}
			if !rb.closed {
				t.Fatalf("body not closed for trace %q", body)
			}
		}
	})

	if _, err := GetServerTrace(nil); err == nil {
		t.Fatal("expected error for nil client in GetServerTrace")
	}
}

func TestFetchLocationsHardening(t *testing.T) {
	t.Run("valid locations sorted and body closed", func(t *testing.T) {
		body := `[{"iata":"SJC","city":"San Jose","cca2":"US","lat":37.36,"lon":-121.92},{"iata":"FRA","city":"Frankfurt","cca2":"DE","lat":50.11,"lon":8.68}]`
		hc, rb, calls := metadataTestClient(http.StatusOK, body, nil)
		locs, err := FetchLocations(hc)
		if err != nil {
			t.Fatalf("FetchLocations returned error: %v", err)
		}
		if len(locs) != 2 || locs[0].IATA != "FRA" || locs[1].IATA != "SJC" {
			t.Fatalf("expected sorted [FRA SJC], got %+v", locs)
		}
		if !rb.closed || *calls != 1 {
			t.Fatalf("closed=%v calls=%d", rb.closed, *calls)
		}
	})

	t.Run("non-200 and redirects rejected", func(t *testing.T) {
		for _, status := range []int{http.StatusFound, http.StatusNoContent, http.StatusBadGateway} {
			header := http.Header{"Location": []string{"https://attacker.example/locations"}}
			hc, rb, calls := metadataTestClient(status, `[{"iata":"FRA"}]`, header)
			if _, err := FetchLocations(hc); err == nil {
				t.Fatalf("expected error for status %d", status)
			}
			if *calls != 1 || !rb.closed {
				t.Fatalf("status %d: calls=%d closed=%v", status, *calls, rb.closed)
			}
		}
	})

	t.Run("oversized locations rejected", func(t *testing.T) {
		hc, rb, _ := metadataTestClient(http.StatusOK, strings.Repeat(" ", maxLocationsBytes+1), nil)
		if _, err := FetchLocations(hc); err == nil {
			t.Fatal("expected oversized locations body to be rejected")
		}
		if !rb.closed {
			t.Fatal("oversized locations body not closed")
		}
	})

	t.Run("empty or invalid locations rejected", func(t *testing.T) {
		bodies := []string{
			``,
			`null`,
			`[]`,
			`{}`,
			`[{"iata":"FRA"}] trailing`,
			`[{"iata":""}]`,
			`[{"iata":"lowercase"}]`,
			`[{"iata":"bad"}]`,
			`[{"iata":"FRA","lat":91,"lon":8}]`,
			`[{"iata":"FRA","lat":50,"lon":-181}]`,
		}
		for _, body := range bodies {
			hc, rb, _ := metadataTestClient(http.StatusOK, body, nil)
			if _, err := FetchLocations(hc); err == nil {
				t.Fatalf("expected invalid locations to be rejected: %q", body)
			}
			if !rb.closed {
				t.Fatalf("body not closed for %q", body)
			}
		}
	})

	if _, err := FetchLocations(nil); err == nil {
		t.Fatal("expected error for nil client in FetchLocations")
	}
}

func TestFindServerInfoUnknownValidColoFallback(t *testing.T) {
	locs := []data.Location{
		{IATA: "FRA", City: "Frankfurt-am-Main", CCA2: "DE", Lat: 50.1109, Lon: 8.6821},
	}

	known, err := FindServerInfo("FRA", locs)
	if err != nil || known.City != "Frankfurt-am-Main" || known.Country != "DE" {
		t.Fatalf("unexpected known lookup: %+v err=%v", known, err)
	}

	fallback, err := FindServerInfo("XYZ", locs)
	if err != nil {
		t.Fatalf("unknown valid colo should not error, got %v", err)
	}
	if fallback.IATA != "XYZ" || fallback.City != "" || fallback.Country != "" {
		t.Fatalf("fallback must keep only IATA without inventing city/country: %+v", fallback)
	}

	for _, bad := range []string{"", "fra", "XX", "XYZ1", "X!Z"} {
		if _, err := FindServerInfo(bad, locs); err == nil {
			t.Fatalf("invalid colo %q should return error", bad)
		}
	}

	servers := buildServerChoices(map[string]string{"XYZ": "203.0.113.9", "FRA": "203.0.113.1"}, 50.1109, 8.6821, "XYZ", "PL", locs)
	if len(servers) != 2 {
		t.Fatalf("expected both known and unknown valid colos, got %+v", servers)
	}
	if servers[0].IATA != "FRA" || servers[1].IATA != "XYZ" {
		t.Fatalf("expected known colo first then fallback colo, got %s, %s", servers[0].IATA, servers[1].IATA)
	}
	if servers[1].IP != "203.0.113.9" || servers[1].City != "" || servers[1].HasDistance {
		t.Fatalf("unexpected fallback server fields: %+v", servers[1])
	}
}

func TestMetadataContextRealCancellation(t *testing.T) {
	cases := []struct {
		name string
		call func(context.Context, *http.Client) error
	}{
		{
			name: "GetServerTraceContext",
			call: func(ctx context.Context, c *http.Client) error {
				_, err := GetServerTraceContext(ctx, c)
				return err
			},
		},
		{
			name: "FetchLocationsContext",
			call: func(ctx context.Context, c *http.Client) error {
				_, err := FetchLocationsContext(ctx, c)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			started := make(chan struct{})
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				close(started)
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
				}
			}))
			defer srv.Close()

			tr := &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
				},
			}
			defer tr.CloseIdleConnections()
			hc := &http.Client{Transport: tr}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				<-started
				cancel()
			}()

			err := tc.call(ctx, hc)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled from in-flight cancellation, got %v", err)
			}

			before := requests.Load()
			preCtx, preCancel := context.WithCancel(context.Background())
			preCancel()
			if err := tc.call(preCtx, hc); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled from pre-canceled context, got %v", err)
			}
			if got := requests.Load(); got != before {
				t.Fatalf("pre-canceled request reached server: requests %d -> %d", before, got)
			}
		})
	}
}

func TestIPv4ProbeTargetsBoundedAnd198Preserved(t *testing.T) {
	cases := []struct {
		name         string
		opts         ProbeOptions
		cidrs        []string
		wantPerRange int
	}{
		{"default", ProbeOptions{}, defaultProbeRanges, defaultProbeCountPerRange},
		{"198 only", ProbeOptions{Only198: true}, probe198Ranges, probe198CountPerRange},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ips := probeIPv4Targets(tc.opts)
			maxTotal := tc.wantPerRange * len(tc.cidrs)
			if len(ips) == 0 || len(ips) > maxTotal {
				t.Fatalf("IPv4 target count %d outside (0, %d]", len(ips), maxTotal)
			}

			nets := make([]*net.IPNet, len(tc.cidrs))
			for i, cidr := range tc.cidrs {
				_, nets[i], _ = net.ParseCIDR(cidr)
			}
			counts := make([]int, len(nets))
			seen := make(map[string]bool)
			for _, ipStr := range ips {
				if seen[ipStr] {
					t.Fatalf("duplicate IPv4 target %s", ipStr)
				}
				seen[ipStr] = true
				ip := net.ParseIP(ipStr)
				if ip == nil || ip.To4() == nil {
					t.Fatalf("non-IPv4 target %q", ipStr)
				}
				matched := false
				for i, n := range nets {
					if n.Contains(ip) {
						counts[i]++
						matched = true
						break
					}
				}
				if !matched {
					t.Fatalf("target %s outside expected ranges %v", ipStr, tc.cidrs)
				}
			}
			for i, c := range counts {
				if c == 0 || c > tc.wantPerRange {
					t.Fatalf("range %s has %d targets, want 1..%d (counts=%v)", tc.cidrs[i], c, tc.wantPerRange, counts)
				}
			}
		})
	}
}

func TestDownsampleIPv6TargetsBoundedUniformAndKeepsSeeds(t *testing.T) {
	proxyURL := &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
	raw, err := ipv6ProbeTargets(ProbeOptions{ProxyURL: proxyURL, IPv6: true})
	if err != nil {
		t.Fatalf("ipv6ProbeTargets returned error: %v", err)
	}

	extraSeeds := []string{"2001:db8:abcd:1::1", "2001:db8:abcd:2::1", "2001:db8:abcd:3::1", "2001:db8:abcd:4::1"}
	candidates := append(append([]string(nil), raw...), extraSeeds...)
	targets := downsampleIPv6Targets(candidates)
	maxAllowed := maxIPv6ProbeTargetsPerRange * (len(ipv6ProbeRanges) + 1)
	if len(targets) == 0 || len(targets) > maxAllowed || len(targets) >= len(candidates) {
		t.Fatalf("downsampled IPv6 count %d invalid (candidates=%d, max=%d)", len(targets), len(candidates), maxAllowed)
	}

	prefixes := make([]netip.Prefix, len(ipv6ProbeRanges))
	for i, cidr := range ipv6ProbeRanges {
		prefixes[i], err = netip.ParsePrefix(cidr)
		if err != nil {
			t.Fatalf("invalid IPv6 range %q: %v", cidr, err)
		}
	}

	perRange := make([]int, len(prefixes))
	extraCount := 0
	set := make(map[string]bool, len(targets))
	for _, s := range targets {
		if set[s] {
			t.Fatalf("duplicate IPv6 target %s", s)
		}
		set[s] = true
		addr, err := netip.ParseAddr(s)
		if err != nil || addr.Is4() {
			t.Fatalf("invalid IPv6 target %q", s)
		}
		matched := false
		for i, p := range prefixes {
			if p.Contains(addr) {
				perRange[i]++
				matched = true
				break
			}
		}
		if !matched {
			extraCount++
		}
	}

	rawInRange := make([]bool, len(prefixes))
	for _, r := range raw {
		addr := netip.MustParseAddr(r)
		for i, p := range prefixes {
			if p.Contains(addr) {
				rawInRange[i] = true
				break
			}
		}
	}
	for i, c := range perRange {
		if c > maxIPv6ProbeTargetsPerRange {
			t.Fatalf("range %s got %d targets, max %d", ipv6ProbeRanges[i], c, maxIPv6ProbeTargetsPerRange)
		}
		if rawInRange[i] && c == 0 {
			t.Fatalf("range %s lost all targets during downsampling", ipv6ProbeRanges[i])
		}
	}
	if extraCount == 0 || extraCount > maxIPv6ProbeTargetsPerRange {
		t.Fatalf("non-range seeds count = %d, want 1..%d", extraCount, maxIPv6ProbeTargetsPerRange)
	}
	for _, seed := range ipv6ProbeSeedIPs {
		if !set[seed] {
			t.Fatalf("seed %s dropped by IPv6 downsampling", seed)
		}
	}
}

func TestProbeColoTargetsConcurrencyCappedAt16(t *testing.T) {
	ips := make([]string, 128)
	for i := range ips {
		ips[i] = fmt.Sprintf("192.0.2.%d", i+1)
	}

	var inFlight, maxSeen atomic.Int32
	probe := func(string, ProbeOptions) (string, error) {
		cur := inFlight.Add(1)
		for {
			m := maxSeen.Load()
			if cur <= m || maxSeen.CompareAndSwap(m, cur) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		inFlight.Add(-1)
		return "FRA", nil
	}

	got := probeColoTargets(ips, ProbeOptions{}, 128, probe)
	if gotMax := maxSeen.Load(); gotMax > 16 {
		t.Fatalf("peak probe concurrency = %d, want <= 16", gotMax)
	}
	if got["FRA"] == "" {
		t.Fatal("expected at least one colo from probes")
	}
}

func TestBuildServerChoicesStrictTotalOrdering(t *testing.T) {
	// MMM is ~0.78 km from both ZZZ and AAA, while AAA is ~1.56 km from ZZZ.
	// A 1 km tolerance ties (ZZZ,MMM) and (MMM,AAA) by IATA yet orders (ZZZ,AAA)
	// by distance, producing a non-transitive cycle. Exact distance must order
	// ZZZ, MMM, AAA regardless of map iteration order; exact ties use IATA.
	locs := []data.Location{
		{IATA: "ZZZ", City: "Zed", CCA2: "DE", Lat: 50.0, Lon: 8.0},
		{IATA: "MMM", City: "Em", CCA2: "DE", Lat: 50.007, Lon: 8.0},
		{IATA: "AAA", City: "Ay", CCA2: "DE", Lat: 50.014, Lon: 8.0},
		{IATA: "QQQ", City: "Cue", CCA2: "DE", Lat: 50.014, Lon: 8.0},
	}
	uniqueColos := map[string]string{
		"ZZZ": "192.0.2.1",
		"MMM": "192.0.2.2",
		"AAA": "192.0.2.3",
		"QQQ": "192.0.2.4",
		"XXX": "192.0.2.5",
		"WWW": "192.0.2.6",
	}
	wantOrder := []string{"ZZZ", "MMM", "AAA", "QQQ", "WWW", "XXX"}

	for run := range 100 {
		servers := buildServerChoices(uniqueColos, 50.0, 8.0, "", "", locs)
		if len(servers) != len(wantOrder) {
			t.Fatalf("run %d: got %d servers, want %d", run, len(servers), len(wantOrder))
		}
		for i, wantIATA := range wantOrder {
			if servers[i].IATA != wantIATA {
				gotOrder := make([]string, len(servers))
				for j, s := range servers {
					gotOrder[j] = s.IATA
				}
				t.Fatalf("run %d: order %v, want %v", run, gotOrder, wantOrder)
			}
		}
		for _, s := range servers[4:] {
			if s.City != "" || s.Country != "" || s.Lat != 0 || s.Lon != 0 || s.HasDistance {
				t.Fatalf("unknown colo %s has fabricated location data: %+v", s.IATA, s)
			}
		}
	}
}

func TestHaversineClampedUnitInterval(t *testing.T) {
	maxDist := math.Pi * earthRadiusKm
	for i := 1; i < 3000; i++ {
		deg := float64(i) * 0.0293
		d := haversine(deg, 0, -deg, 180)
		if math.IsNaN(d) || math.IsInf(d, 0) || d < 0 || d > maxDist*(1+1e-12) {
			t.Fatalf("haversine(%v, 0, %v, 180) = %v, want finite in [0, %v]", deg, -deg, d, maxDist)
		}
	}
	if d := haversine(48.8566, 2.3522, 48.8566, 2.3522); d != 0 {
		t.Fatalf("identical points distance = %v, want 0", d)
	}
}
