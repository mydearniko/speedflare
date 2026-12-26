package location

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func configureGeoIPTest(t *testing.T, server *httptest.Server) {
	t.Helper()

	originalEndpoint := geoIPEndpoint
	originalAttempts := geoIPAttempts
	originalClient := geoIPClient
	originalHedgeDelay := geoIPHedgeDelay

	geoIPEndpoint = server.URL + "/"
	geoIPAttempts = 1
	geoIPHedgeDelay = 5 * time.Millisecond
	geoIPClient = func(ipv4Only, ipv6Only bool, interfaceOrIP, proxyAddress string) (*http.Client, error) {
		return server.Client(), nil
	}

	t.Cleanup(func() {
		geoIPEndpoint = originalEndpoint
		geoIPAttempts = originalAttempts
		geoIPClient = originalClient
		geoIPHedgeDelay = originalHedgeDelay
	})
}

func TestGetUserCoordinatesLooksUpIPv6Address(t *testing.T) {
	requestErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/2001:db8::1234"; got != want {
			requestErr <- fmt.Errorf("request path mismatch: got %q want %q", got, want)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		if fields := r.URL.Query().Get("fields"); !strings.Contains(fields, "latitude") || !strings.Contains(fields, "longitude") {
			requestErr <- fmt.Errorf("coordinate fields missing from request: %q", fields)
			http.Error(w, "missing fields", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ip":"2001:db8::1234","success":true,"type":"IPv6","latitude":50.0755,"longitude":14.4378}`)
	}))
	t.Cleanup(server.Close)
	configureGeoIPTest(t, server)

	var gotIPv4Only, gotIPv6Only bool
	var gotInterface string
	var gotProxy string
	geoIPClient = func(ipv4Only, ipv6Only bool, interfaceOrIP, proxyAddress string) (*http.Client, error) {
		gotIPv4Only = ipv4Only
		gotIPv6Only = ipv6Only
		gotInterface = interfaceOrIP
		gotProxy = proxyAddress
		return server.Client(), nil
	}

	lat, lon, err := GetUserCoordinates("2001:db8::10", "2001:db8::1234", false, true, "socks5h://proxy.test:1080")
	if err != nil {
		t.Fatalf("GetUserCoordinates returned error: %v", err)
	}
	select {
	case err := <-requestErr:
		t.Fatal(err)
	default:
	}

	if lat != 50.0755 || lon != 14.4378 {
		t.Fatalf("unexpected coordinates: got %.4f, %.4f", lat, lon)
	}
	if gotIPv4Only || !gotIPv6Only {
		t.Fatalf("unexpected address-family options: ipv4Only=%v ipv6Only=%v", gotIPv4Only, gotIPv6Only)
	}
	if gotInterface != "2001:db8::10" {
		t.Fatalf("source address mismatch: got %q", gotInterface)
	}
	if gotProxy != "socks5h://proxy.test:1080" {
		t.Fatalf("proxy address mismatch: got %q", gotProxy)
	}
}

func TestGetUserCoordinatesRejectsProviderError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"success":false,"message":"Invalid IP address"}`)
	}))
	t.Cleanup(server.Close)
	configureGeoIPTest(t, server)

	_, _, err := GetUserCoordinates("", "2001:db8::1234", false, true, "")
	if err == nil {
		t.Fatal("expected provider error, got nil")
	}
	if !strings.Contains(err.Error(), "Invalid IP address") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGeoIPRequestURLRejectsInvalidPublicIP(t *testing.T) {
	_, err := geoIPRequestURL("https://ipwho.is/", "not-an-ip")
	if err == nil {
		t.Fatal("expected invalid public IP error, got nil")
	}
}

func TestGeoIPRequestURLSupportsBothAddressFamilies(t *testing.T) {
	tests := []struct {
		name     string
		publicIP string
		wantPath string
	}{
		{name: "IPv4", publicIP: "192.0.2.10", wantPath: "/192.0.2.10"},
		{name: "IPv6", publicIP: "2001:db8::10", wantPath: "/2001:db8::10"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rawURL, err := geoIPRequestURL("https://ipwho.is/", tt.publicIP)
			if err != nil {
				t.Fatalf("geoIPRequestURL returned error: %v", err)
			}

			req, err := http.NewRequest(http.MethodGet, rawURL, nil)
			if err != nil {
				t.Fatalf("parse generated URL: %v", err)
			}
			if req.URL.Path != tt.wantPath {
				t.Fatalf("path mismatch: got %q want %q", req.URL.Path, tt.wantPath)
			}
		})
	}
}

func TestNewGeoIPHTTPClientUsesShortRequestTimeout(t *testing.T) {
	httpClient, err := newGeoIPHTTPClient(false, true, "2001:db8::10", "")
	if err != nil {
		t.Fatalf("newGeoIPHTTPClient returned error: %v", err)
	}
	if got, want := httpClient.Timeout, 8*time.Second; got != want {
		t.Fatalf("timeout mismatch: got %v want %v", got, want)
	}
}

type geoIPRoundTripFunc func(*http.Request) (*http.Response, error)

func (f geoIPRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type geoIPTestTransport struct {
	roundTrip   geoIPRoundTripFunc
	onCloseIdle func()
}

func (t *geoIPTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.roundTrip(req)
}

func (t *geoIPTestTransport) CloseIdleConnections() {
	if t.onCloseIdle != nil {
		t.onCloseIdle()
	}
}

type geoIPTrackedBody struct {
	io.Reader
	onClose func()
}

func (b *geoIPTrackedBody) Close() error {
	if b.onClose != nil {
		b.onClose()
	}
	return nil
}

func configureGeoIPTransportTest(t *testing.T, transport http.RoundTripper) {
	t.Helper()

	originalEndpoint := geoIPEndpoint
	originalAttempts := geoIPAttempts
	originalClient := geoIPClient
	originalHedgeDelay := geoIPHedgeDelay

	geoIPEndpoint = "https://geoip.invalid/"
	geoIPAttempts = 3
	geoIPHedgeDelay = 5 * time.Millisecond
	geoIPClient = func(ipv4Only, ipv6Only bool, interfaceOrIP, proxyAddress string) (*http.Client, error) {
		return &http.Client{Transport: transport}, nil
	}

	t.Cleanup(func() {
		geoIPEndpoint = originalEndpoint
		geoIPAttempts = originalAttempts
		geoIPClient = originalClient
		geoIPHedgeDelay = originalHedgeDelay
	})
}

func newGeoIPTestResponse(req *http.Request, payload string, onClose func()) *http.Response {
	header := make(http.Header)
	header.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Header:        header,
		Body:          &geoIPTrackedBody{Reader: strings.NewReader(payload), onClose: onClose},
		ContentLength: int64(len(payload)),
		Request:       req,
	}
}

func TestGetUserCoordinatesAvoidsDuplicateFastRequests(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"success":true,"latitude":50.0755,"longitude":14.4378}`)
	}))
	t.Cleanup(server.Close)
	configureGeoIPTest(t, server)
	geoIPAttempts = 3
	geoIPHedgeDelay = time.Second

	lat, lon, err := GetUserCoordinates("", "198.51.100.23", false, false, "")
	if err != nil {
		t.Fatalf("GetUserCoordinates returned error: %v", err)
	}
	if lat != 50.0755 || lon != 14.4378 {
		t.Fatalf("unexpected coordinates: got %.4f, %.4f", lat, lon)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("fast lookup made %d requests, want 1", got)
	}
}

func TestGetUserCoordinatesConcurrentSuccessWinsAndJoins(t *testing.T) {
	const (
		attempts = 3
		payload  = `{"success":true,"latitude":48.2082,"longitude":16.3738}`
	)

	tests := []struct {
		name      string
		roundTrip func(id int32, req *http.Request, allStarted <-chan struct{}) (*http.Response, error)
	}{
		{
			name: "failures settle before success",
			roundTrip: func(id int32, req *http.Request, allStarted <-chan struct{}) (*http.Response, error) {
				if id < attempts {
					<-allStarted
					time.Sleep(5 * time.Millisecond)
					return nil, errors.New("concurrent attempt failure")
				}
				<-allStarted
				time.Sleep(20 * time.Millisecond)
				return newGeoIPTestResponse(req, payload, nil), nil
			},
		},
		{
			name: "success settles before late failures",
			roundTrip: func(id int32, req *http.Request, allStarted <-chan struct{}) (*http.Response, error) {
				if id == 1 {
					<-allStarted
					time.Sleep(5 * time.Millisecond)
					return newGeoIPTestResponse(req, payload, nil), nil
				}
				<-allStarted
				time.Sleep(30 * time.Millisecond)
				return nil, errors.New("failure after success")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var started, roundTripsDone, openBodies atomic.Int32
			allStarted := make(chan struct{})

			transport := &geoIPTestTransport{}
			transport.roundTrip = func(req *http.Request) (*http.Response, error) {
				id := started.Add(1)
				defer roundTripsDone.Add(1)
				if id == attempts {
					close(allStarted)
				}
				// Wrap response bodies so cleanup can verify they were closed.
				resp, err := tt.roundTrip(id, req, allStarted)
				if err != nil || resp == nil {
					return resp, err
				}
				openBodies.Add(1)
				originalBody := resp.Body
				resp.Body = &geoIPTrackedBody{
					Reader: originalBody,
					onClose: func() {
						openBodies.Add(-1)
						_ = originalBody.Close()
					},
				}
				return resp, nil
			}

			var closeIdleCalls atomic.Int32
			var closeIdleBeforeJoin atomic.Bool
			transport.onCloseIdle = func() {
				closeIdleCalls.Add(1)
				if roundTripsDone.Load() != started.Load() || openBodies.Load() != 0 {
					closeIdleBeforeJoin.Store(true)
				}
			}
			configureGeoIPTransportTest(t, transport)

			lat, lon, err := GetUserCoordinates("192.0.2.40", "2001:db8::77", false, true, "")
			if err != nil {
				t.Fatalf("GetUserCoordinates returned error despite success: %v", err)
			}
			if lat != 48.2082 || lon != 16.3738 {
				t.Fatalf("unexpected coordinates: got %.4f, %.4f", lat, lon)
			}
			if got := closeIdleCalls.Load(); got != 1 {
				t.Fatalf("CloseIdleConnections calls = %d, want 1", got)
			}
			if closeIdleBeforeJoin.Load() {
				t.Fatal("CloseIdleConnections ran before requests joined or bodies closed")
			}
			if got := started.Load(); got != attempts {
				t.Fatalf("started %d attempts, want %d", got, attempts)
			}
			if got := openBodies.Load(); got != 0 {
				t.Fatalf("%d response bodies still open", got)
			}
		})
	}
}

func TestGetUserCoordinatesRejectsBadResponses(t *testing.T) {
	valid := `{"success":true,"latitude":50.0755,"longitude":14.4378}`
	tests := []struct {
		name       string
		status     int
		body       string
		publicIP   string
		wantSubstr string
	}{
		{name: "http status", status: http.StatusServiceUnavailable, body: "temporarily unavailable", wantSubstr: "status 503"},
		{name: "truncated json", status: http.StatusOK, body: `{"success":`, wantSubstr: ""},
		{name: "trailing json", status: http.StatusOK, body: valid + ` {}`, wantSubstr: ""},
		{name: "oversized body", status: http.StatusOK, body: valid + strings.Repeat(" ", maxGeoIPResponseBytes), wantSubstr: "geoip response too large"},
		{name: "zero coordinates", status: http.StatusOK, body: `{"success":true,"latitude":0,"longitude":0}`, wantSubstr: "zero coordinates received"},
		{name: "latitude too large", status: http.StatusOK, body: `{"success":true,"latitude":90.1,"longitude":14}`, wantSubstr: "invalid geographic coordinates"},
		{name: "latitude too small", status: http.StatusOK, body: `{"success":true,"latitude":-90.1,"longitude":14}`, wantSubstr: "invalid geographic coordinates"},
		{name: "longitude too large", status: http.StatusOK, body: `{"success":true,"latitude":50,"longitude":180.1}`, wantSubstr: "invalid geographic coordinates"},
		{name: "longitude too small", status: http.StatusOK, body: `{"success":true,"latitude":50,"longitude":-180.1}`, wantSubstr: "invalid geographic coordinates"},
		{name: "overflow float", status: http.StatusOK, body: `{"success":true,"latitude":1e400,"longitude":14}`, wantSubstr: ""},
		{name: "nan literal", status: http.StatusOK, body: `{"success":true,"latitude":NaN,"longitude":14}`, wantSubstr: ""},
		{
			name:       "provider message redacts input IP",
			status:     http.StatusOK,
			body:       `{"success":false,"message":"Invalid IP address 2001:0db8::1234 (2001:db8::1234)","ip":"2001:db8::1234"}`,
			publicIP:   "2001:0db8::1234",
			wantSubstr: "Invalid IP address",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			}))
			t.Cleanup(server.Close)
			configureGeoIPTest(t, server)

			_, _, err := GetUserCoordinates("", tt.publicIP, false, true, "")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if tt.wantSubstr != "" && !strings.Contains(err.Error(), tt.wantSubstr) {
				t.Fatalf("error %q does not contain %q", err, tt.wantSubstr)
			}
			if strings.Contains(err.Error(), "2001:0db8::1234") || strings.Contains(err.Error(), "2001:db8::1234") {
				t.Fatalf("error exposes user IP: %v", err)
			}
		})
	}
}

func TestGetUserCoordinatesErrorsDoNotExposeUserIP(t *testing.T) {
	t.Run("observed IP in provider message", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"success":false,"message":"Lookup failed for 198.51.100.42","ip":"198.51.100.42"}`)
		}))
		t.Cleanup(server.Close)
		configureGeoIPTest(t, server)

		_, _, err := GetUserCoordinates("", "", false, false, "")
		if err == nil {
			t.Fatal("expected provider error, got nil")
		}
		if !strings.Contains(err.Error(), "Lookup failed for") || strings.Contains(err.Error(), "198.51.100.42") {
			t.Fatalf("unexpected provider error: %v", err)
		}
	})

	t.Run("URL error", func(t *testing.T) {
		transport := &geoIPTestTransport{
			roundTrip: func(req *http.Request) (*http.Response, error) {
				return nil, &url.Error{
					Op:  "Get",
					URL: req.URL.String(),
					Err: errors.New("connect to 198.51.100.42 failed"),
				}
			},
		}
		configureGeoIPTransportTest(t, transport)
		geoIPAttempts = 1

		_, _, err := GetUserCoordinates("", "198.51.100.42", false, false, "")
		if err == nil {
			t.Fatal("expected transport error, got nil")
		}
		if strings.Contains(err.Error(), "198.51.100.42") {
			t.Fatalf("transport error exposes user IP: %v", err)
		}
	})

	t.Run("invalid public IP input", func(t *testing.T) {
		configureGeoIPTransportTest(t, &geoIPTestTransport{})
		_, _, err := GetUserCoordinates("", "secret-invalid-address", false, false, "")
		if err == nil {
			t.Fatal("expected invalid public IP error, got nil")
		}
		if strings.Contains(err.Error(), "secret-invalid-address") {
			t.Fatalf("input validation error echoes input: %v", err)
		}
	})
}

func TestValidateGeoIPCoordinatesBoundariesAndZeroPolicy(t *testing.T) {
	tests := []struct {
		name    string
		lat     float64
		lon     float64
		wantErr string
	}{
		{name: "equator only zero", lat: 0, lon: 14.4378},
		{name: "prime meridian only zero", lat: 50.0755, lon: 0},
		{name: "positive bounds", lat: 90, lon: 180},
		{name: "negative bounds", lat: -90, lon: -180},
		{name: "null island rejected", lat: 0, lon: 0, wantErr: "zero coordinates received"},
		{name: "NaN latitude", lat: math.NaN(), lon: 14, wantErr: "invalid geographic coordinates"},
		{name: "infinite longitude", lat: 50, lon: math.Inf(1), wantErr: "invalid geographic coordinates"},
		{name: "negative infinite latitude", lat: math.Inf(-1), lon: 14, wantErr: "invalid geographic coordinates"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateGeoIPCoordinates(tt.lat, tt.lon)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got error %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}
