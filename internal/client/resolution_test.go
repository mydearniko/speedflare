package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func check(t *testing.T, ok bool, format string, args ...any) {
	if !ok {
		t.Fatalf(format, args...)
	}
}
func hasIP(ips []net.IP, s string) bool {
	return slices.ContainsFunc(ips, func(ip net.IP) bool { return ip.String() == s })
}
func waitSig(t *testing.T, ch <-chan struct{}) {
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting on signal")
	}
}

func TestDNSRaceSkipsEmptyAnswers(t *testing.T) {
	ips, err := raceDNSServers(t.Context(), 2, func(ctx context.Context, i int) ([]net.IP, error) {
		if i == 0 {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return []net.IP{net.ParseIP("192.0.2.1")}, nil
		}
	})
	check(t, err == nil && hasIP(ips, "192.0.2.1"), "lost usable answer: %v, %v", ips, err)
	_, err = raceDNSServers(t.Context(), 2, func(context.Context, int) ([]net.IP, error) { return nil, nil })
	check(t, err != nil, "empty DNS answers reported success")
}

func TestCombineDNSFamilies(t *testing.T) {
	types := []uint16{dns.TypeA, dns.TypeAAAA}
	// Both answers present, AAAA delayed slightly so it arrives after A (within grace).
	answers := map[uint16][]net.IP{dns.TypeA: {net.ParseIP("192.0.2.1")}, dns.TypeAAAA: {net.ParseIP("2001:db8::1")}}
	delays := map[uint16]time.Duration{dns.TypeAAAA: 20 * time.Millisecond}
	ips, err := combineDNSFamilies(context.Background(), 5*time.Second, types, func(_ context.Context, qt uint16) ([]net.IP, error) { time.Sleep(delays[qt]); return answers[qt], nil })
	check(t, err == nil && len(ips) == 2 && hasIP(ips, "192.0.2.1") && hasIP(ips, "2001:db8::1"), "union: ips=%v err=%v", ips, err)
	// A failed family must not erase the other family's successful answer.
	for _, fail := range types {
		want := map[uint16]string{dns.TypeA: "2001:db8::1", dns.TypeAAAA: "192.0.2.1"}[fail]
		ipMap := map[uint16][]net.IP{dns.TypeA: answers[dns.TypeA], dns.TypeAAAA: answers[dns.TypeAAAA]}
		delete(ipMap, fail)
		errs := map[uint16]error{fail: errors.New("family lookup failed")}
		ips, err := combineDNSFamilies(context.Background(), time.Second, types, func(_ context.Context, qt uint16) ([]net.IP, error) { return ipMap[qt], errs[qt] })
		check(t, err == nil && len(ips) == 1 && hasIP(ips, want), "fail=%d: ips=%v err=%v, want %s", fail, ips, err, want)
	}
	// Parent cancellation (not internal timeout) must release blocked lookups promptly.
	pctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, exited := make(chan struct{}, 2), make(chan struct{}, 2)
	resCh := make(chan error, 1)
	go func() {
		_, err := combineDNSFamilies(pctx, time.Minute, types, func(qctx context.Context, _ uint16) ([]net.IP, error) {
			started <- struct{}{}
			<-qctx.Done()
			exited <- struct{}{}
			return nil, qctx.Err()
		})
		resCh <- err
	}()
	<-started
	<-started
	cancel()
	waitSig(t, exited)
	waitSig(t, exited)
	cancelErr := <-resCh
	check(t, errors.Is(cancelErr, context.Canceled), "err=%v, want context.Canceled", cancelErr)
}

func TestCombineDNSFamiliesOwnTimeoutKeepsCollectedIPs(t *testing.T) {
	types := []uint16{dns.TypeA, dns.TypeAAAA}
	aaaaExited := make(chan struct{})
	// Short own timeout well below familyGraceTimeout so the own deadline, not
	// the grace timer, is what ends the lookup.
	ips, err := combineDNSFamilies(context.Background(), 100*time.Millisecond, types, func(qctx context.Context, qt uint16) ([]net.IP, error) {
		if qt == dns.TypeA {
			return []net.IP{net.ParseIP("192.0.2.1")}, nil
		}
		<-qctx.Done()
		close(aaaaExited)
		return nil, qctx.Err()
	})
	check(t, err == nil && len(ips) == 1 && hasIP(ips, "192.0.2.1"), "own timeout: ips=%v err=%v, want collected A", ips, err)
	waitSig(t, aaaaExited)
}

func TestCombineDNSFamiliesParentCancelWinsOverCollectedIPs(t *testing.T) {
	types := []uint16{dns.TypeA, dns.TypeAAAA}
	pctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	aReturned := make(chan struct{})
	resCh := make(chan error, 1)
	go func() {
		ips, err := combineDNSFamilies(pctx, time.Minute, types, func(qctx context.Context, qt uint16) ([]net.IP, error) {
			if qt == dns.TypeA {
				defer close(aReturned)
				return []net.IP{net.ParseIP("192.0.2.1")}, nil
			}
			<-qctx.Done()
			return nil, qctx.Err()
		})
		if err == nil && len(ips) != 0 {
			err = fmt.Errorf("returned IPs %v on parent cancellation", ips)
		}
		resCh <- err
	}()
	<-aReturned
	// Allow the A result to be drained into the union before canceling the parent.
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-resCh:
		check(t, errors.Is(err, context.Canceled), "parent cancel err=%v, want context.Canceled", err)
	case <-time.After(2 * time.Second):
		t.Fatal("parent cancellation did not release combineDNSFamilies promptly")
	}
}

func TestNewSourceBoundDialer(t *testing.T) {
	local := &localAddrs{ipv4: &net.TCPAddr{IP: net.ParseIP("192.0.2.10")}, ipv6: &net.TCPAddr{IP: net.ParseIP("2001:db8::10")}}
	for _, tc := range []struct{ network, remote, want string }{
		{"tcp", "203.0.113.1:443", "*net.TCPAddr|192.0.2.10:0"}, {"tcp4", "203.0.113.1:443", "*net.TCPAddr|192.0.2.10:0"},
		{"udp", "203.0.113.1:53", "*net.UDPAddr|192.0.2.10:0"}, {"udp4", "203.0.113.1:53", "*net.UDPAddr|192.0.2.10:0"},
		{"tcp", "[2001:db8::20]:443", "*net.TCPAddr|[2001:db8::10]:0"}, {"tcp6", "[2001:db8::20]:443", "*net.TCPAddr|[2001:db8::10]:0"},
		{"udp", "[2001:db8::20]:53", "*net.UDPAddr|[2001:db8::10]:0"}, {"udp6", "[2001:db8::20]:53", "*net.UDPAddr|[2001:db8::10]:0"},
	} {
		d, err := newSourceBoundDialer(local, tc.remote, tc.network, time.Second)
		check(t, err == nil && d != nil && d.Timeout == time.Second && fmt.Sprintf("%T|%v", d.LocalAddr, d.LocalAddr) == tc.want, "%s %s: got d=%v err=%v, want %s", tc.network, tc.remote, d, err, tc.want)
	}
	remotes := []string{"[2001:db8::20]:53", "203.0.113.1:443"}
	for _, network := range []string{"tcp", "udp"} {
		for i, l := range []*localAddrs{{ipv4: local.ipv4}, {ipv6: local.ipv6}} {
			d, err := newSourceBoundDialer(l, remotes[i], network, time.Second)
			check(t, err != nil && d == nil, "%s %s: got d=%v err=%v, want family mismatch error", network, remotes[i], d, err)
		}
	}
}

func TestParseProxyURLErrorsDoNotEchoCredentials(t *testing.T) {
	const secret = "s3cr3t-Passw0rd"
	for _, in := range []string{"http://user:" + secret + "%zz@proxy.example:8080", "socks5://user:" + secret + "@proxy.example:%zz", "http://user:" + secret + "@proxy.example:8080/\x7f", "ftp://user:" + secret + "@proxy.example:21", "http://user:" + secret + "@:8080", "http://" + secret + "%zz@proxy.example"} {
		u, err := parseProxyURL(in)
		check(t, err != nil && u == nil && !strings.Contains(err.Error(), secret) && !strings.Contains(err.Error(), in), "leak or missing error for %q: u=%v err=%v", in, u, err)
	}
}
