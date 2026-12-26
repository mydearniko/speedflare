package location

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mydearniko/speedflare/internal/client"
	"github.com/mydearniko/speedflare/internal/data"
)

var defaultProbeRanges = []string{
	"162.159.128.0/19",
	"104.16.176.0/20",
	"172.66.40.0/21",
	"172.67.176.0/20",
	"188.114.97.0/24",
	"198.41.192.0/21",
	"198.41.200.0/21",
}

var probe198Ranges = []string{
	"198.41.192.0/21",
	"198.41.200.0/21",
}

const (
	defaultProbeCountPerRange   = 2
	probe198CountPerRange       = 6
	maxIPv6ProbeTargetsPerRange = 2
	probeWorkerLimit            = 16
	maxTraceBytes               = 4096
	maxLocationsBytes           = 2 << 20
	probeTimeout                = 2500 * time.Millisecond
	probeTLSHandshakeTimeout    = 1500 * time.Millisecond
	earthRadiusKm               = 6371.0
)

// probeRangesFor returns the immutable range selection for one probe run.
func probeRangesFor(opts ProbeOptions) ([]string, int) {
	if opts.Only198 {
		return slices.Clone(probe198Ranges), probe198CountPerRange
	}
	return slices.Clone(defaultProbeRanges), defaultProbeCountPerRange
}

func isValidColo(colo string) bool {
	if len(colo) != 3 {
		return false
	}
	for i := range 3 {
		if colo[i] < 'A' || colo[i] > 'Z' {
			return false
		}
	}
	return true
}

func getWithoutRedirects(ctx context.Context, httpClient *http.Client, rawURL string) (*http.Response, error) {
	if httpClient == nil {
		return nil, errors.New("nil HTTP client")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	// Copy instead of mutating the caller's client, which may be shared.
	c := *httpClient
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func readCapped(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxBytes)
	}
	return data, nil
}

func GetServerTrace(httpClient *http.Client) (map[string]string, error) {
	return GetServerTraceContext(context.Background(), httpClient)
}

func GetServerTraceContext(ctx context.Context, httpClient *http.Client) (map[string]string, error) {
	resp, err := getWithoutRedirects(ctx, httpClient, "https://speed.cloudflare.com/cdn-cgi/trace")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("trace request returned status %d", resp.StatusCode)
	}

	body, err := readCapped(resp.Body, maxTraceBytes)
	if err != nil {
		return nil, fmt.Errorf("reading trace response: %w", err)
	}

	info := make(map[string]string)
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			info[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	ipText := info["ip"]
	addr, err := netip.ParseAddr(ipText)
	if err != nil || addr.IsUnspecified() {
		return nil, fmt.Errorf("trace response has invalid ip %q", ipText)
	}
	if !isValidColo(info["colo"]) {
		return nil, fmt.Errorf("trace response has invalid colo %q", info["colo"])
	}
	return info, nil
}

func FetchLocations(httpClient *http.Client) ([]data.Location, error) {
	return FetchLocationsContext(context.Background(), httpClient)
}

func FetchLocationsContext(ctx context.Context, httpClient *http.Client) ([]data.Location, error) {
	resp, err := getWithoutRedirects(ctx, httpClient, "https://speed.cloudflare.com/locations")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("locations request returned status %d", resp.StatusCode)
	}

	body, err := readCapped(resp.Body, maxLocationsBytes)
	if err != nil {
		return nil, fmt.Errorf("reading locations response: %w", err)
	}

	var locations []data.Location
	if err := json.Unmarshal(body, &locations); err != nil {
		return nil, fmt.Errorf("decoding locations response: %w", err)
	}
	if len(locations) == 0 {
		return nil, errors.New("locations response is empty")
	}
	for _, loc := range locations {
		if !isValidColo(loc.IATA) {
			return nil, fmt.Errorf("locations response has invalid IATA %q", loc.IATA)
		}
		if loc.Lat < -90 || loc.Lat > 90 || loc.Lon < -180 || loc.Lon > 180 {
			return nil, fmt.Errorf("location %s has out-of-range coordinates", loc.IATA)
		}
	}

	slices.SortFunc(locations, func(a, b data.Location) int {
		return strings.Compare(a.IATA, b.IATA)
	})

	return locations, nil
}

func findLocation(iata string, locs []data.Location) (data.Location, bool) {
	for _, loc := range locs {
		if loc.IATA == iata {
			return loc, true
		}
	}
	return data.Location{}, false
}

func FindServerInfo(iata string, locs []data.Location) (data.Server, error) {
	if loc, ok := findLocation(iata, locs); ok {
		return data.Server{
			IATA:    loc.IATA,
			City:    loc.City,
			Country: loc.CCA2,
			Lat:     loc.Lat,
			Lon:     loc.Lon,
		}, nil
	}
	// A valid PoP reported by Cloudflare may be absent from the locations list;
	// fall back to its IATA without inventing a city so tests can still run.
	if isValidColo(iata) {
		return data.Server{IATA: iata}, nil
	}
	return data.Server{}, fmt.Errorf("server location not found for %q", iata)
}

type serverCandidate struct {
	server       data.Server
	sortDistance float64
	hasLocation  bool
}

// ProbeColos determines the closest servers.
// userLat/userLon: Explicit coordinates from GeoIP.
// userColo: The current Cloudflare PoP, used only as a last-resort sorting hint.
// userCountryCode: Country code from Cloudflare trace.
type ProbeOptions struct {
	InterfaceOrIP string
	IPv6          bool
	ProxyURL      *url.URL
	Insecure      bool
	Only198       bool
}

func ProbeColos(userLat, userLon float64, userColo string, userCountryCode string, allLocs []data.Location, opts ProbeOptions) ([]data.Server, error) {
	var ips []string
	if opts.IPv6 {
		var err error
		ips, err = ipv6ProbeTargets(opts)
		if err != nil {
			return nil, err
		}
		ips = downsampleIPv6Targets(ips)
	} else {
		ips = probeIPv4Targets(opts)
	}

	uniqueColos := probeColoTargets(ips, opts, probeWorkerLimit, probeSingleIP)
	return buildServerChoices(uniqueColos, userLat, userLon, userColo, userCountryCode, allLocs), nil
}

func probeIPv4Targets(opts ProbeOptions) []string {
	ranges, countPerRange := probeRangesFor(opts)
	seen := make(map[string]struct{})
	var ips []string
	for _, cidr := range ranges {
		generated, err := generateRandomIPs(cidr, countPerRange)
		if err != nil {
			continue
		}
		for _, ip := range generated {
			if _, exists := seen[ip]; exists {
				continue
			}
			seen[ip] = struct{}{}
			ips = append(ips, ip)
		}
	}
	return ips
}

// downsampleIPv6Targets bounds probing to at most maxIPv6ProbeTargetsPerRange targets
// per range while keeping seeds and uniform coverage across all ranges.
func downsampleIPv6Targets(targets []string) []string {
	prefixes := make([]netip.Prefix, 0, len(ipv6ProbeRanges))
	for _, cidr := range ipv6ProbeRanges {
		if p, err := netip.ParsePrefix(cidr); err == nil {
			prefixes = append(prefixes, p)
		}
	}

	buckets := make([][]string, len(prefixes))
	var extra []string
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		addr, err := netip.ParseAddr(target)
		if err != nil || addr.Is4() {
			continue
		}
		s := addr.String()
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		idx := -1
		for i, p := range prefixes {
			if p.Contains(addr) {
				idx = i
				break
			}
		}
		if idx >= 0 {
			buckets[idx] = append(buckets[idx], s)
		} else {
			extra = append(extra, s)
		}
	}

	out := make([]string, 0, (len(prefixes)+1)*maxIPv6ProbeTargetsPerRange)
	for _, b := range buckets {
		if len(b) == 0 {
			continue
		}
		// Index 0 preserves any seed in this range; the midpoint samples the rest.
		out = append(out, b[0])
		if len(b) > 1 {
			out = append(out, b[len(b)/2])
		}
	}
	out = append(out, extra[:min(len(extra), maxIPv6ProbeTargetsPerRange)]...)
	return out
}

type coloProbeFunc func(string, ProbeOptions) (string, error)

func probeColoTargets(ips []string, opts ProbeOptions, concurrency int, probe coloProbeFunc) map[string]string {
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > probeWorkerLimit {
		concurrency = probeWorkerLimit
	}
	if concurrency > len(ips) {
		concurrency = len(ips)
	}

	// A fixed pool avoids parking one goroutine (and its stack) per target.
	var (
		mu          sync.Mutex
		wg          sync.WaitGroup
		next        atomic.Int64
		uniqueColos = make(map[string]string)
	)
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= len(ips) {
					return
				}
				targetIP := ips[i]
				colo, err := probe(targetIP, opts)
				if err != nil || colo == "" {
					continue
				}
				mu.Lock()
				if _, exists := uniqueColos[colo]; !exists {
					uniqueColos[colo] = targetIP
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	return uniqueColos
}

func buildServerChoices(uniqueColos map[string]string, userLat, userLon float64, userColo string, userCountryCode string, allLocs []data.Location) []data.Server {
	displayLat, displayLon, hasDisplayReference := resolveDisplayReference(userLat, userLon, userCountryCode, allLocs)
	sortLat, sortLon, hasSortReference := displayLat, displayLon, hasDisplayReference

	if !hasSortReference {
		if loc, ok := findLocation(userColo, allLocs); ok {
			sortLat = loc.Lat
			sortLon = loc.Lon
			hasSortReference = true
		}
	}

	choiceCandidates := make([]serverCandidate, 0, len(uniqueColos))
	for colo, ip := range uniqueColos {
		loc, known := findLocation(colo, allLocs)
		if !known && !isValidColo(colo) {
			continue
		}

		info := data.Server{IATA: colo, IP: ip}
		if known {
			info.City = loc.City
			info.Country = loc.CCA2
			info.Lat = loc.Lat
			info.Lon = loc.Lon
			if hasDisplayReference {
				info.Distance = haversine(displayLat, displayLon, info.Lat, info.Lon)
				info.HasDistance = true
			}
		}

		candidate := serverCandidate{server: info, hasLocation: known}
		if known && hasSortReference {
			candidate.sortDistance = haversine(sortLat, sortLon, loc.Lat, loc.Lon)
		}
		choiceCandidates = append(choiceCandidates, candidate)
	}

	slices.SortFunc(choiceCandidates, func(a, b serverCandidate) int {
		// Priority 1: Same country as user
		s1InCountry := userCountryCode != "" && a.server.Country == userCountryCode
		s2InCountry := userCountryCode != "" && b.server.Country == userCountryCode

		if s1InCountry && !s2InCountry {
			return -1
		}
		if !s1InCountry && s2InCountry {
			return 1
		}

		// Priority 2: Known locations before IATA-only fallback colos
		if a.hasLocation != b.hasLocation {
			if a.hasLocation {
				return -1
			}
			return 1
		}

		// Priority 3: Exact distance (if available); no tolerance, which breaks transitivity.
		if hasSortReference && a.hasLocation {
			if c := cmp.Compare(a.sortDistance, b.sortDistance); c != 0 {
				return c
			}
		}

		// Priority 4: Alphabetical IATA
		return strings.Compare(a.server.IATA, b.server.IATA)
	})

	servers := make([]data.Server, 0, len(choiceCandidates))
	for _, candidate := range choiceCandidates {
		servers = append(servers, candidate.server)
	}

	return servers
}

func resolveDisplayReference(userLat, userLon float64, userCountryCode string, allLocs []data.Location) (float64, float64, bool) {
	if userLat != 0 || userLon != 0 {
		return userLat, userLon, true
	}
	if userCountryCode == "" {
		return 0, 0, false
	}

	var latSum, lonSum float64
	var count int
	for _, loc := range allLocs {
		if loc.CCA2 == userCountryCode {
			latSum += loc.Lat
			lonSum += loc.Lon
			count++
		}
	}
	if count == 0 {
		return 0, 0, false
	}

	return latSum / float64(count), lonSum / float64(count), true
}

func probeSingleIP(ip string, opts ProbeOptions) (string, error) {
	targetIP := net.ParseIP(ip)
	if targetIP == nil {
		return "", fmt.Errorf("invalid probe IP %q", ip)
	}

	proxyAddress := ""
	if opts.ProxyURL != nil {
		proxyAddress = opts.ProxyURL.String()
	}

	ipv4Only := targetIP.To4() != nil
	ipv6Only := !ipv4Only
	if opts.ProxyURL != nil {
		// Flags select the Cloudflare target family; the local hop to a proxy
		// may legitimately use the other address family.
		ipv4Only, ipv6Only = false, false
	}

	httpClient, err := client.NewHTTPClient(ipv4Only, ipv6Only, opts.InterfaceOrIP, opts.Insecure, ip, proxyAddress)
	if err != nil {
		return "", err
	}
	defer httpClient.CloseIdleConnections()

	if bt, ok := httpClient.Transport.(*client.BrowserTransport); ok && bt.Transport != nil {
		tr := bt.Transport
		if opts.ProxyURL == nil {
			// Direct probes must not be diverted by an environment proxy, nor
			// bypass an explicit proxy due to NO_PROXY (handled above).
			tr.Proxy = nil
			bt.RewriteOrigin = false
		}
		tr.TLSHandshakeTimeout = probeTLSHandshakeTimeout
		tr.DisableKeepAlives = true
		// Each probe is one tiny GET over a throwaway connection: skip HTTP/2
		// framing state and extra ALPN negotiation.
		tr.ForceAttemptHTTP2 = false
		if tr.TLSClientConfig != nil {
			tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
	}
	httpClient.Timeout = probeTimeout
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	req, err := http.NewRequest(http.MethodGet, "https://speed.cloudflare.com/cdn-cgi/trace", nil)
	if err != nil {
		return "", err
	}
	req.Host = "speed.cloudflare.com"

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("probe returned status %d", resp.StatusCode)
	}

	body, err := readCapped(resp.Body, maxTraceBytes)
	if err != nil {
		return "", fmt.Errorf("reading probe response: %w", err)
	}
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "colo="); ok {
			colo := strings.TrimSpace(v)
			if isValidColo(colo) {
				return colo, nil
			}
			return "", fmt.Errorf("probe returned invalid colo %q", colo)
		}
	}
	return "", fmt.Errorf("no colo found")
}

func haversine(lat1, lon1, lat2, lon2 float64) float64 {
	const degToRad = math.Pi / 180.0
	dLat := (lat2 - lat1) * degToRad
	dLon := (lon2 - lon1) * degToRad

	lat1 = lat1 * degToRad
	lat2 = lat2 * degToRad

	sinDLat2 := math.Sin(dLat / 2)
	sinDLon2 := math.Sin(dLon / 2)

	a := sinDLat2*sinDLat2 + sinDLon2*sinDLon2*math.Cos(lat1)*math.Cos(lat2)
	a = min(max(a, 0), 1)
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))

	return earthRadiusKm * c
}
func generateRandomIPs(cidr string, count int) ([]string, error) {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, err
	}

	ipv4 := ipnet.IP.To4()
	if ipv4 == nil {
		return nil, fmt.Errorf("probe range %q is not IPv4", cidr)
	}
	if count <= 0 {
		return nil, nil
	}

	mask, _ := ipnet.Mask.Size()
	size := 32 - mask
	totalHosts := uint64(1) << uint(size)
	if uint64(count) > totalHosts {
		count = int(totalHosts)
	}

	// CIDR host counts are powers of two, so masking avoids modulo bias and
	// sampling without replacement avoids probing the same IP twice.
	offsetMask := uint32(totalHosts - 1)
	seen := make(map[uint32]struct{}, count)
	ips := make([]string, 0, count)
	startIP := binary.BigEndian.Uint32(ipv4)

	for len(ips) < count {
		offset := rand.Uint32() & offsetMask
		if _, exists := seen[offset]; exists {
			continue
		}
		seen[offset] = struct{}{}
		ipInt := startIP + offset

		ips = append(ips, netip.AddrFrom4([4]byte{
			byte(ipInt >> 24),
			byte(ipInt >> 16),
			byte(ipInt >> 8),
			byte(ipInt),
		}).String())
	}
	return ips, nil
}
