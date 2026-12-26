package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"

	"github.com/fatih/color"
	"github.com/spf13/pflag"

	"github.com/mydearniko/speedflare/internal/app"
	"github.com/mydearniko/speedflare/internal/client"
	"github.com/mydearniko/speedflare/internal/location"
	"github.com/mydearniko/speedflare/internal/output"
)

const maxLatencyAttempts = 1000

var (
	version          = "DEV"
	jsonOutput       = pflag.BoolP("json", "j", false, "Output results in JSON format.")
	list             = pflag.Bool("list", false, "List all Cloudflare server locations.")
	ipv4             = pflag.BoolP("ipv4", "4", false, "Use IPv4 only connection.")
	ipv6             = pflag.BoolP("ipv6", "6", false, "Use IPv6 only connection.")
	interfaceName    = pflag.StringP("interface", "I", "", "Network interface or source IP address to use.")
	originIP         = pflag.StringP("origin-ip", "O", "", "Override speed.cloudflare.com with a specific origin IP address.")
	proxyAddress     = pflag.String("proxy", "", "Proxy URL for HTTP(S) requests (http, https, socks5, or socks5h).")
	latencyAttempts  = pflag.IntP("latency-attempts", "l", 10, "Number of latency attempts.")
	singleConnection = pflag.BoolP("single", "s", false, "Use a single connection instead of multiple.")
	uploadOnly       = pflag.BoolP("upload-only", "U", false, "Run only the upload test.")
	downloadOnly     = pflag.BoolP("download-only", "D", false, "Run only the download test.")
	latencyOnly      = pflag.BoolP("latency-only", "L", false, "Run only the latency test.")
	bidirectional    = pflag.BoolP("bidirectional", "B", false, "Run upload and download tests at the same time.")
	continuous       = pflag.BoolP("continuous", "C", false, "Run upload-only, download-only, or bidirectional continuously until interrupted.")
	downloadLimit    = pflag.Float64P("download-limit", "d", 0, "Limit aggregate download speed in Mbps (0 = unlimited).")
	uploadLimit      = pflag.Float64P("upload-limit", "u", 0, "Limit aggregate upload speed in Mbps (0 = unlimited).")
	workers          = pflag.IntP("workers", "w", 6, "Number of workers for multithreaded speedtests.")
	insecure         = pflag.Bool("insecure", false, "Skip TLS certificate verification (UNSAFE).")
	hideIP           = pflag.Bool("hide-ip", false, "Hide the IP address in output.")
	probe198Only     = pflag.Bool("198", false, "Use only 198.41.192.0/21 and 198.41.200.0/21 for IPv4 datacenter probing.")
)

func resolveTestMode(upload, download, latency, bidirectional bool) (app.TestMode, error) {
	selected := 0
	if upload {
		selected++
	}
	if download {
		selected++
	}
	if latency {
		selected++
	}
	if bidirectional {
		selected++
	}
	if selected > 1 {
		return app.TestModeDefault, fmt.Errorf("--upload-only (-U), --download-only (-D), --latency-only (-L), and --bidirectional (-B) are mutually exclusive")
	}

	switch {
	case upload:
		return app.TestModeUploadOnly, nil
	case download:
		return app.TestModeDownloadOnly, nil
	case latency:
		return app.TestModeLatencyOnly, nil
	case bidirectional:
		return app.TestModeBidirectional, nil
	default:
		return app.TestModeDefault, nil
	}
}

func validateContinuousFlag(mode app.TestMode, enabled bool) error {
	if !enabled {
		return nil
	}
	if mode != app.TestModeUploadOnly && mode != app.TestModeDownloadOnly && mode != app.TestModeBidirectional {
		return fmt.Errorf("--continuous (-C) requires --upload-only (-U), --download-only (-D), or --bidirectional (-B)")
	}
	return nil
}

func validateSpeedLimit(name string, mbps float64) error {
	if math.IsNaN(mbps) || math.IsInf(mbps, 0) || mbps < 0 || math.IsInf(mbps*1e6, 0) {
		return fmt.Errorf("--%s must be a finite, non-negative number of Mbps", name)
	}
	return nil
}

func validateWorkerCount(n int) error {
	if n <= 0 {
		return fmt.Errorf("--workers (-w) must be a positive number")
	}
	if n > app.MaxWorkers {
		return fmt.Errorf("--workers (-w) must not exceed %d", app.MaxWorkers)
	}
	return nil
}

func validateLatencyAttempts(n int) error {
	if n <= 0 {
		return fmt.Errorf("--latency-attempts (-l) must be a positive number")
	}
	if n > maxLatencyAttempts {
		return fmt.Errorf("--latency-attempts (-l) must not exceed %d", maxLatencyAttempts)
	}
	return nil
}

func useIPv6ForProbing(traceIP string, ipv4Only, ipv6Only bool) bool {
	if ipv6Only {
		return true
	}
	if ipv4Only {
		return false
	}

	ip := net.ParseIP(traceIP)
	return ip != nil && ip.To4() == nil
}

// redactDiagnostic removes proxy credentials (always) and user IPs (when hideIP
// is set) from diagnostics before they are written to stderr. Bare passwords are
// only removed when explicitly labeled as a password so short passwords do not
// corrupt unrelated words (e.g. password "p" in "proxy").
func redactDiagnostic(msg string, hideIP bool, secrets, ips []string) string {
	var passwords []string
	seen := make(map[string]bool)
	for _, s := range secrets {
		if s == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[redacted]")
		// Userinfo entries ("user:pass") also carry a password that may appear
		// standalone after an explicit "password" label.
		if !strings.Contains(s, "://") {
			if i := strings.IndexByte(s, ':'); i >= 0 && i+1 < len(s) {
				if pw := s[i+1:]; !seen[pw] {
					seen[pw] = true
					passwords = append(passwords, pw)
				}
			}
		}
	}
	for _, pw := range passwords {
		suffix := ""
		switch c := pw[len(pw)-1]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_':
			suffix = `\b`
		}
		re := regexp.MustCompile(`(?i)(password(?:\s*[:=]\s*|\s+))` + regexp.QuoteMeta(pw) + suffix)
		msg = re.ReplaceAllString(msg, "${1}[redacted]")
	}
	if hideIP {
		for _, ip := range ips {
			if ip != "" {
				msg = strings.ReplaceAll(msg, ip, "---")
			}
		}
	}
	return msg
}

func proxySecrets(u *url.URL, raw string) []string {
	secrets := []string{raw}
	if u != nil {
		secrets = append(secrets, u.String())
		if u.User != nil {
			if pw, ok := u.User.Password(); ok {
				secrets = append(secrets, u.User.String(), u.User.Username()+":"+pw)
			}
		}
	}
	return secrets
}

func isCharDevice(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func main() {
	os.Exit(run())
}

func run() int {
	pflag.Usage = func() {
		out := os.Stderr
		fmt.Fprintf(out, "Usage: %s [options...]\n\n", os.Args[0])
		fmt.Fprintln(out, "Measure network speed using Cloudflare's network.")
		fmt.Fprintln(out, "\nOptions:")
		pflag.PrintDefaults()
		fmt.Fprintf(out, "\nVersion: %s\n", version)
		fmt.Fprintln(out, "Homepage: https://github.com/mydearniko/speedflare")
	}
	pflag.CommandLine.Init(os.Args[0], pflag.ContinueOnError)
	err := pflag.CommandLine.Parse(os.Args[1:])
	if err != nil {
		if err == pflag.ErrHelp {
			return 0
		}
		fmt.Fprintf(os.Stderr, "\nError parsing flags: %v\n", err)
		return 2
	}

	if *ipv4 && *ipv6 {
		fmt.Fprintln(os.Stderr, "Error: --ipv4 (-4) and --ipv6 (-6) flags cannot be used together.")
		return 2
	}

	mode, err := resolveTestMode(*uploadOnly, *downloadOnly, *latencyOnly, *bidirectional)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v.\n", err)
		return 2
	}
	if err := validateContinuousFlag(mode, *continuous); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v.\n", err)
		return 2
	}
	if err := validateSpeedLimit("download-limit (-d)", *downloadLimit); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v.\n", err)
		return 2
	}
	if err := validateSpeedLimit("upload-limit (-u)", *uploadLimit); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v.\n", err)
		return 2
	}
	if err := validateWorkerCount(*workers); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v.\n", err)
		return 2
	}
	if err := validateLatencyAttempts(*latencyAttempts); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v.\n", err)
		return 2
	}

	if *originIP != "" {
		ip := net.ParseIP(*originIP)
		if ip == nil {
			fmt.Fprintf(os.Stderr, "Error: --origin-ip must be a valid IP address, got %q.\n", *originIP)
			return 2
		}
		if *ipv4 && ip.To4() == nil {
			fmt.Fprintln(os.Stderr, "Error: --origin-ip must be an IPv4 address when --ipv4 (-4) is used.")
			return 2
		}
		if *ipv6 && ip.To4() != nil {
			fmt.Fprintln(os.Stderr, "Error: --origin-ip must be an IPv6 address when --ipv6 (-6) is used.")
			return 2
		}
	}

	effectiveProxyURL, err := client.EffectiveProxyURL(*proxyAddress, "https://speed.cloudflare.com/")
	secrets := proxySecrets(effectiveProxyURL, *proxyAddress)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid proxy configuration: %s.\n",
			redactDiagnostic(err.Error(), false, secrets, nil))
		return 2
	}
	proxyActive := effectiveProxyURL != nil
	effectiveInterfaceName := *interfaceName
	safeIface := effectiveInterfaceName
	var userIPs []string
	if net.ParseIP(effectiveInterfaceName) != nil {
		userIPs = append(userIPs, effectiveInterfaceName)
		if *hideIP {
			safeIface = "---"
		}
	}

	if *singleConnection {
		if pflag.CommandLine.Changed("workers") {
			if !*jsonOutput {
				yellow := color.New(color.FgYellow).FprintfFunc()
				yellow(os.Stderr, "Warning: --workers (-w) flag is ignored when --single (-s) is used.\n")
			}
		}
		*workers = 1
	}

	// Initial Client Creation (for trace and location fetching). Early setup uses
	// default OS signal handling so Ctrl-C/SIGTERM is never swallowed.
	selectedOriginIP := *originIP
	httpClient, err := client.NewHTTPClient(*ipv4, *ipv6, effectiveInterfaceName, *insecure, selectedOriginIP, *proxyAddress)
	if err != nil {
		msg := redactDiagnostic(err.Error(), *hideIP, secrets, userIPs)
		fmt.Fprintf(os.Stderr, "Error creating HTTP client: %s\n", msg)
		handleClientError(err.Error(), safeIface)
		return 1
	}
	defer httpClient.CloseIdleConnections()

	if *list {
		if err := output.ShowLocations(httpClient, *jsonOutput); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %s\n", redactDiagnostic(err.Error(), *hideIP, secrets, userIPs))
			return 1
		}
		return 0
	}

	output.PrintHeader(*jsonOutput, version)

	if *insecure && !*jsonOutput {
		yellow := color.New(color.FgYellow).FprintfFunc()
		yellow(os.Stderr, "Warning: Skipping TLS certificate verification (--insecure). This is potentially unsafe!\n")
	}
	if proxyActive && !*jsonOutput {
		yellow := color.New(color.FgYellow).FprintfFunc()
		yellow(os.Stderr, "Warning: Proxy configured; colo detection and speed tests will use the proxy egress.\n")
	}

	// 1. Get basic info
	trace, err := location.GetServerTrace(httpClient)
	if err != nil {
		msg := redactDiagnostic(err.Error(), *hideIP, secrets, userIPs)
		fmt.Fprintf(os.Stderr, "Error getting trace: %s\n", msg)
		handleClientError(err.Error(), safeIface)
		return 1
	}
	userIPs = append(userIPs, trace["ip"])

	locs, err := location.FetchLocations(httpClient)
	if err != nil {
		msg := redactDiagnostic(err.Error(), *hideIP, secrets, userIPs)
		fmt.Fprintf(os.Stderr, "Error getting locations: %s\n", msg)
		handleClientError(err.Error(), safeIface)
		return 1
	}

	// 2. Probe for Fragmentation
	suppressIntro := false

	if selectedOriginIP == "" {
		probeIPv6 := useIPv6ForProbing(trace["ip"], *ipv4, *ipv6)
		// GeoIP lookup sends the public IP to third-party providers; never do it
		// when the user asked to hide their IP. (0,0) falls back to country centroid.
		userLat, userLon := 0.0, 0.0
		if !*hideIP {
			lat, lon, geoErr := location.GetUserCoordinates(effectiveInterfaceName, trace["ip"], *ipv4, *ipv6, *proxyAddress)
			if geoErr != nil {
				if !*jsonOutput {
					yellow := color.New(color.FgYellow).FprintfFunc()
					yellow(os.Stderr, "Warning: GeoIP lookup failed (%s). Falling back to Cloudflare country estimate.\n",
						redactDiagnostic(geoErr.Error(), *hideIP, secrets, userIPs))
				}
			} else {
				userLat, userLon = lat, lon
			}
		}

		// Pass Coordinates + Trace Colo + Trace Country + Locations Lib
		servers, err := location.ProbeColos(userLat, userLon, trace["colo"], trace["loc"], locs, location.ProbeOptions{
			InterfaceOrIP: effectiveInterfaceName,
			IPv6:          probeIPv6,
			ProxyURL:      effectiveProxyURL,
			Insecure:      *insecure,
			Only198:       *probe198Only,
		})
		if err == nil && len(servers) > 0 {
			selectedIndex := 0
			interactiveSelection := len(servers) > 1 && !*jsonOutput && isCharDevice(os.Stdin) && isCharDevice(os.Stdout)
			if interactiveSelection {
				output.PrintClientInfo(trace, *jsonOutput, *hideIP)
				selectedIndex, err = output.SelectServer(servers)
				if err != nil {
					if errors.Is(err, context.Canceled) {
						return 130
					}
					fmt.Fprintf(os.Stderr, "Error selecting server: %s\n",
						redactDiagnostic(err.Error(), *hideIP, secrets, userIPs))
					return 1
				}
				suppressIntro = true
			}

			httpClient.CloseIdleConnections()
			selectedOriginIP = servers[selectedIndex].IP
			httpClient, err = client.NewHTTPClient(*ipv4, *ipv6, effectiveInterfaceName, *insecure, selectedOriginIP, *proxyAddress)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error creating client for selected colo: %s\n",
					redactDiagnostic(err.Error(), *hideIP, secrets, userIPs))
				return 1
			}
			defer httpClient.CloseIdleConnections()
			if interactiveSelection {
				fmt.Println()
			}
		}
	}

	// Intercept Interrupt/SIGTERM only for the speed test itself; early setup above
	// keeps default signal behavior and continuous user-stop returns measured data.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	results, err := app.RunSpeedTest(httpClient, app.RunOptions{
		Context:           ctx,
		LatencyAttempts:   *latencyAttempts,
		Workers:           *workers,
		SingleConnection:  *singleConnection,
		JSONOutput:        *jsonOutput,
		SuppressIntro:     suppressIntro,
		HideIP:            *hideIP,
		OriginIP:          selectedOriginIP,
		Locations:         locs,
		Mode:              mode,
		Continuous:        *continuous,
		DownloadLimitMbps: *downloadLimit,
		UploadLimitMbps:   *uploadLimit,
	})
	canceled := ctx.Err() != nil
	stop()

	if err != nil {
		msg := redactDiagnostic(err.Error(), *hideIP, secrets, userIPs)
		fmt.Fprintf(os.Stderr, "Error during speed test: %s\n", msg)
		handleClientError(err.Error(), safeIface)
		if !*insecure && strings.Contains(msg, "certificate signed by unknown authority") {
			fmt.Fprintln(os.Stderr, "Hint: System's root CA certificates might be missing or outdated.")
			fmt.Fprintln(os.Stderr, "Hint: If you trust the network, try the --insecure flag (use with caution).")
		} else if !*insecure && (strings.Contains(msg, "certificate") || strings.Contains(msg, "tls")) {
			fmt.Fprintln(os.Stderr, "Hint: If you trust the network, try the --insecure flag (use with caution).")
		}
		if canceled {
			return 130
		}
		return 1
	}

	if *jsonOutput {
		if err := output.OutputJSON(results); err != nil {
			fmt.Fprintf(os.Stderr, "Error writing JSON output: %s\n",
				redactDiagnostic(err.Error(), *hideIP, secrets, userIPs))
			return 1
		}
	}
	return 0
}

func handleClientError(errMsg string, iface string) {
	if strings.Contains(errMsg, "failed to find interface") {
		fmt.Fprintln(os.Stderr, "Hint: Ensure the specified interface name exists and is correct.")
	} else if strings.Contains(errMsg, "no suitable IP address found") {
		fmt.Fprintf(os.Stderr, "Hint: Check if interface %q has an IP address matching the requested family (IPv4/IPv6).\n", iface)
	} else if strings.Contains(errMsg, "DNS resolution failed") || strings.Contains(errMsg, "no such host") {
		fmt.Fprintln(os.Stderr, "Hint: Check network connectivity and DNS settings. Try forcing IPv4 (-4) or IPv6 (-6).")
	} else if strings.Contains(errMsg, "proxy") || strings.Contains(errMsg, "socks") || strings.Contains(errMsg, "407") {
		fmt.Fprintln(os.Stderr, "Hint: Check the proxy URL, credentials, and reachability.")
	} else if strings.Contains(errMsg, "connection failed") || strings.Contains(errMsg, "dial tcp") {
		fmt.Fprintln(os.Stderr, "Hint: Check network connectivity, firewall rules, or try specifying a source IP/interface with -I.")
	}
}
