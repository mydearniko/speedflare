package location

import (
	"net"
	"reflect"
	"sync"
	"testing"
)

func TestProbeRangesForImmutableSelection(t *testing.T) {
	defaults, defaultCount := probeRangesFor(ProbeOptions{})
	if !reflect.DeepEqual(defaults, defaultProbeRanges) {
		t.Fatalf("default probe ranges mismatch: got %v want %v", defaults, defaultProbeRanges)
	}
	if defaultCount != defaultProbeCountPerRange {
		t.Fatalf("default probe count mismatch: got %d want %d", defaultCount, defaultProbeCountPerRange)
	}

	// Mutating one caller's selection must never affect later selections.
	defaults[0] = "192.0.2.0/24"
	only198, _ := probeRangesFor(ProbeOptions{Only198: true})
	only198[0] = "192.0.2.0/24"

	againDefault, againDefaultCount := probeRangesFor(ProbeOptions{})
	again198, again198Count := probeRangesFor(ProbeOptions{Only198: true})
	if !reflect.DeepEqual(againDefault, defaultProbeRanges) || againDefaultCount != defaultProbeCountPerRange {
		t.Fatalf("default selection was mutated: got %v (%d)", againDefault, againDefaultCount)
	}
	if !reflect.DeepEqual(again198, probe198Ranges) || again198Count != probe198CountPerRange {
		t.Fatalf("198-only selection was mutated: got %v (%d)", again198, again198Count)
	}
}

func TestProbeRangesForConcurrentNoSharedState(t *testing.T) {
	var wg sync.WaitGroup
	for g := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wantOnly198 := g%2 == 1
			for range 50 {
				ranges, count := probeRangesFor(ProbeOptions{Only198: wantOnly198})
				if wantOnly198 {
					if !reflect.DeepEqual(ranges, probe198Ranges) || count != probe198CountPerRange {
						t.Errorf("unexpected 198-only selection: %v (%d)", ranges, count)
						return
					}
				} else if !reflect.DeepEqual(ranges, defaultProbeRanges) || count != defaultProbeCountPerRange {
					t.Errorf("unexpected default selection: %v (%d)", ranges, count)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Verify deterministically after concurrent readers as well.
	if ranges, count := probeRangesFor(ProbeOptions{Only198: true}); !reflect.DeepEqual(ranges, probe198Ranges) || count != probe198CountPerRange {
		t.Fatalf("198-only selection changed after concurrent use: %v (%d)", ranges, count)
	}
}

func TestProbeIPv4TargetsBoundedUniqueAndScoped(t *testing.T) {
	cases := []struct {
		name       string
		opts       ProbeOptions
		wantCIDRs  []string
		maxTargets int
	}{
		{
			name:       "default",
			opts:       ProbeOptions{},
			wantCIDRs:  defaultProbeRanges,
			maxTargets: len(defaultProbeRanges) * defaultProbeCountPerRange,
		},
		{
			name:       "198 only",
			opts:       ProbeOptions{Only198: true},
			wantCIDRs:  probe198Ranges,
			maxTargets: len(probe198Ranges) * probe198CountPerRange,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ips := probeIPv4Targets(tc.opts)
			if len(ips) == 0 {
				t.Fatal("expected probe targets, got none")
			}
			if len(ips) > tc.maxTargets {
				t.Fatalf("target count %d exceeds budget %d", len(ips), tc.maxTargets)
			}

			networks := make([]*net.IPNet, 0, len(tc.wantCIDRs))
			for _, cidr := range tc.wantCIDRs {
				_, n, err := net.ParseCIDR(cidr)
				if err != nil {
					t.Fatalf("invalid CIDR %q: %v", cidr, err)
				}
				networks = append(networks, n)
			}

			seen := make(map[string]struct{}, len(ips))
			for _, ipStr := range ips {
				ip := net.ParseIP(ipStr)
				if ip == nil || ip.To4() == nil {
					t.Fatalf("non-IPv4 target %q", ipStr)
				}
				if _, dup := seen[ipStr]; dup {
					t.Fatalf("duplicate target %q", ipStr)
				}
				seen[ipStr] = struct{}{}

				inScope := false
				for _, n := range networks {
					if n.Contains(ip) {
						inScope = true
						break
					}
				}
				if !inScope {
					t.Fatalf("target %s is outside expected ranges %v", ipStr, tc.wantCIDRs)
				}
			}
		})
	}
}

func TestGenerateRandomIPsUniqueCappedAndRejectsIPv6(t *testing.T) {
	ips, err := generateRandomIPs("192.0.2.0/24", 255)
	if err != nil {
		t.Fatalf("generateRandomIPs returned error: %v", err)
	}
	if len(ips) != 255 {
		t.Fatalf("expected 255 unique IPs from /24, got %d", len(ips))
	}
	_, network, _ := net.ParseCIDR("192.0.2.0/24")
	seen := make(map[string]struct{}, len(ips))
	for _, ip := range ips {
		if !network.Contains(net.ParseIP(ip)) {
			t.Fatalf("IP %s outside %s", ip, network)
		}
		if _, dup := seen[ip]; dup {
			t.Fatalf("duplicate IP %s", ip)
		}
		seen[ip] = struct{}{}
	}

	small, err := generateRandomIPs("192.0.2.0/30", 100)
	if err != nil {
		t.Fatalf("generateRandomIPs /30 returned error: %v", err)
	}
	if len(small) != 4 {
		t.Fatalf("expected 4 addresses from /30 cap, got %d", len(small))
	}

	if _, err := generateRandomIPs("2606:4700::/32", 10); err == nil {
		t.Fatal("expected error for IPv6 CIDR in generateRandomIPs")
	}
}
