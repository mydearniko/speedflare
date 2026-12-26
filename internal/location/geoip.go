package location

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mydearniko/speedflare/internal/client"
)

const maxGeoIPResponseBytes = 64 << 10

type geoIPResponse struct {
	IP        string  `json:"ip"`
	Success   bool    `json:"success"`
	Message   string  `json:"message"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

type geoIPAttemptResult struct {
	data geoIPResponse
	err  error
}

var (
	geoIPEndpoint   = "https://ipwho.is/"
	geoIPAttempts   = 3
	geoIPClient     = newGeoIPHTTPClient
	geoIPHedgeDelay = 150 * time.Millisecond
)

// GetUserCoordinates looks up user coordinates with bounded, hedged attempts
// and returns the first valid result. Fast lookups make one request, while slow
// or failing lookups can overlap bounded retries. publicIP makes the lookup
// independent of the address family used to reach the API, which is important
// on dual-stack systems.
func GetUserCoordinates(interfaceOrIP, publicIP string, ipv4Only, ipv6Only bool, proxyAddress string) (float64, float64, error) {
	endpoint, err := geoIPRequestURL(geoIPEndpoint, publicIP)
	if err != nil {
		return 0, 0, err
	}

	httpClient, err := geoIPClient(ipv4Only, ipv6Only, interfaceOrIP, proxyAddress)
	if err != nil {
		return 0, 0, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	attempts := geoIPAttempts
	if attempts < 1 {
		attempts = 1
	}

	results := make(chan geoIPAttemptResult, attempts)
	errCh := make(chan error, attempts)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
		httpClient.CloseIdleConnections()
	}()

	redactions := []string{strings.TrimSpace(publicIP)}
	if ip := net.ParseIP(redactions[0]); ip != nil {
		redactions = append(redactions, ip.String())
	}

	launched, completed, inFlight := 0, 0, 0
	launch := func() {
		launched++
		inFlight++
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- fetchGeoIP(ctx, httpClient, endpoint, redactions)
		}()
	}

	launch()
	for completed < launched || launched < attempts {
		var hedge <-chan time.Time
		if launched < attempts && inFlight > 0 {
			hedge = time.After(geoIPHedgeDelay)
		}

		select {
		case res := <-results:
			completed++
			inFlight--
			if res.err == nil {
				return res.data.Latitude, res.data.Longitude, nil
			}
			errCh <- res.err
			if launched < attempts {
				launch()
			}
		case <-hedge:
			if launched < attempts {
				launch()
			}
		case <-ctx.Done():
			cancel()
			wg.Wait()
			for {
				select {
				case res := <-results:
					if res.err == nil {
						return res.data.Latitude, res.data.Longitude, nil
					}
					errCh <- res.err
				default:
					return 0, 0, collectGeoIPErrors(errCh, errors.New("geoip timed out"))
				}
			}
		}
	}

	return 0, 0, collectGeoIPErrors(errCh, errors.New("geoip failed"))
}

func fetchGeoIP(ctx context.Context, httpClient *http.Client, endpoint string, redactions []string) geoIPAttemptResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return geoIPAttemptResult{err: errors.New(redactGeoIPText(err.Error(), redactions))}
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Speedflare/1.0)")

	resp, err := httpClient.Do(req)
	if err != nil {
		for {
			urlErr, ok := err.(*url.Error)
			if !ok || urlErr.Err == nil {
				break
			}
			err = urlErr.Err
		}
		return geoIPAttemptResult{err: errors.New(redactGeoIPText(err.Error(), redactions))}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return geoIPAttemptResult{err: fmt.Errorf("status %d", resp.StatusCode)}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGeoIPResponseBytes+1))
	if err != nil {
		return geoIPAttemptResult{err: errors.New(redactGeoIPText(err.Error(), redactions))}
	}
	if len(body) > maxGeoIPResponseBytes {
		return geoIPAttemptResult{err: errors.New("geoip response too large")}
	}

	var data geoIPResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return geoIPAttemptResult{err: errors.New(redactGeoIPText(err.Error(), redactions))}
	}

	responseRedactions := redactions
	if strings.TrimSpace(data.IP) != "" {
		extra := []string{data.IP}
		if ip := net.ParseIP(strings.TrimSpace(data.IP)); ip != nil {
			extra = append(extra, ip.String())
		}
		responseRedactions = slices.Concat(redactions, extra)
	}
	if !data.Success {
		message := strings.TrimSpace(data.Message)
		if message == "" {
			message = "lookup was unsuccessful"
		}
		return geoIPAttemptResult{err: errors.New(redactGeoIPText(message, responseRedactions))}
	}
	if err := validateGeoIPCoordinates(data.Latitude, data.Longitude); err != nil {
		return geoIPAttemptResult{err: err}
	}
	return geoIPAttemptResult{data: data}
}

func validateGeoIPCoordinates(lat, lon float64) error {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lon) || math.IsInf(lon, 0) ||
		lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return errors.New("invalid geographic coordinates")
	}
	if lat == 0 && lon == 0 {
		return errors.New("zero coordinates received")
	}
	return nil
}

func redactGeoIPText(text string, values []string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			text = strings.ReplaceAll(text, value, "<redacted>")
		}
	}
	return text
}

func geoIPRequestURL(rawEndpoint, publicIP string) (string, error) {
	endpoint, err := url.Parse(rawEndpoint)
	if err != nil {
		return "", fmt.Errorf("invalid geoip endpoint: %w", err)
	}

	publicIP = strings.TrimSpace(publicIP)
	if publicIP != "" {
		ip := net.ParseIP(publicIP)
		if ip == nil {
			return "", errors.New("invalid public IP for geoip lookup")
		}
		endpoint = endpoint.JoinPath(ip.String())
	}

	query := endpoint.Query()
	query.Set("fields", "success,message,ip,type,latitude,longitude")
	endpoint.RawQuery = query.Encode()
	return endpoint.String(), nil
}

func newGeoIPHTTPClient(ipv4Only, ipv6Only bool, interfaceOrIP, proxyAddress string) (*http.Client, error) {
	httpClient, err := client.NewHTTPClient(ipv4Only, ipv6Only, interfaceOrIP, false, "", proxyAddress)
	if err != nil {
		return nil, fmt.Errorf("creating GeoIP client: %w", err)
	}

	clone := *httpClient
	clone.Timeout = 8 * time.Second
	return &clone, nil
}

func collectGeoIPErrors(errCh <-chan error, fallback error) error {
	var errs []string
	for {
		select {
		case err := <-errCh:
			if err != nil {
				errs = append(errs, err.Error())
			}
		default:
			if len(errs) == 0 {
				return fallback
			}
			slices.Sort(errs)
			errs = slices.Compact(errs)
			return fmt.Errorf("geoip failed: %v", errs)
		}
	}
}
