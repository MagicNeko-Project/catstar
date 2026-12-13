package probe

import (
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
)

func durPtr(d time.Duration) *config.Duration {
	v := config.Duration(d)
	return &v
}

func startLocalTCPServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return ln.Addr().String()
}

// startLocalDNSServer starts a minimal RFC 1035 UDP responder returning 192.0.2.1 (A) or 2001:db8::1 (AAAA).
func startLocalDNSServer(t *testing.T, answerIP net.IP) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp4: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			// Find end of QNAME.
			idx := 12
			for idx < n && buf[idx] != 0 {
				idx += int(buf[idx]) + 1
			}
			if idx+5 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(buf[idx+1 : idx+3])
			questionEnd := idx + 5

			resp := make([]byte, 0, questionEnd+32)
			resp = append(resp, buf[:questionEnd]...)
			// Standard response, recursion available, no error.
			resp[2] = 0x81
			resp[3] = 0x80
			binary.BigEndian.PutUint16(resp[6:8], 0) // ANCOUNT default 0

			v4 := answerIP.To4()
			if qtype == 1 && v4 != nil {
				binary.BigEndian.PutUint16(resp[6:8], 1)
				// Pointer to QNAME at offset 12 (0xC00C), TYPE A, CLASS IN, TTL 60, RDLENGTH 4
				resp = append(resp, 0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x04)
				resp = append(resp, v4...)
			} else if qtype == 28 && v4 == nil && len(answerIP) == net.IPv6len {
				binary.BigEndian.PutUint16(resp[6:8], 1)
				resp = append(resp, 0xc0, 0x0c, 0x00, 0x1c, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x10)
				resp = append(resp, answerIP...)
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	return pc.LocalAddr().String()
}

func TestTCPProbeSuccessAndFailure(t *testing.T) {
	addr := startLocalTCPServer(t)

	// Acquire a guaranteed unused closed port.
	closedLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen temp: %v", err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()

	runner := NewRunner([]config.ProbeConfig{
		{Name: "up", Type: config.ProbeTCP, Target: addr, Family: config.FamilyIPv4, Timeout: durPtr(2 * time.Second)},
		{Name: "down", Type: config.ProbeTCP, Target: closedAddr, Family: config.FamilyIPv4, Timeout: durPtr(2 * time.Second)},
	}, config.Quorum{Mode: config.QuorumAny})

	cycle := runner.Check(context.Background())
	if !cycle.Online {
		t.Fatalf("expected Online=true with quorum=any, got %+v", cycle)
	}
	if cycle.Passed != 1 || cycle.Total != 2 || cycle.Required != 1 {
		t.Errorf("unexpected summary: %+v", cycle)
	}
	if !cycle.Results[0].OK || cycle.Results[1].OK {
		t.Errorf("unexpected individual results: %+v", cycle.Results)
	}
}

func TestDNSProbeAgainstLocalServer(t *testing.T) {
	dnsV4 := startLocalDNSServer(t, net.ParseIP("192.0.2.1"))
	dnsV6 := startLocalDNSServer(t, net.ParseIP("2001:db8::1"))

	runner := NewRunner([]config.ProbeConfig{
		{
			Name:    "dns-v4",
			Type:    config.ProbeDNS,
			Domain:  "probe.example.test",
			Server:  dnsV4,
			Family:  config.FamilyIPv4,
			Timeout: durPtr(2 * time.Second),
		},
		{
			Name:    "dns-v6-over-v4-server",
			Type:    config.ProbeDNS,
			Domain:  "probe.example.test",
			Server:  dnsV6,
			Family:  config.FamilyIPv6,
			Timeout: durPtr(2 * time.Second),
		},
		{
			Name:    "dns-v6-missing-aaaa",
			Type:    config.ProbeDNS,
			Domain:  "probe.example.test",
			Server:  dnsV4,
			Family:  config.FamilyIPv6,
			Timeout: durPtr(2 * time.Second),
		},
	}, config.Quorum{Mode: config.QuorumCount, Count: 2})

	cycle := runner.Check(context.Background())
	if !cycle.Online || cycle.Passed != 2 {
		t.Fatalf("expected Online=true with Passed=2, got %+v", cycle)
	}
	if !cycle.Results[0].OK || !cycle.Results[1].OK || cycle.Results[2].OK {
		t.Errorf("unexpected DNS results: %+v", cycle.Results)
	}
}

func TestHTTPProbeStatusAndCaptivePortalRedirectRejection(t *testing.T) {
	var seenUserAgent atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUserAgent.Store(r.Header.Get("User-Agent"))
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/204":
			w.WriteHeader(http.StatusNoContent)
		case "/portal":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
				w.WriteHeader(http.StatusOK)
			}
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	runner := NewRunner([]config.ProbeConfig{
		{Name: "any-2xx", Type: config.ProbeHTTP, URL: srv.URL + "/204", Timeout: durPtr(2 * time.Second)},
		{Name: "exact-204", Type: config.ProbeHTTP, URL: srv.URL + "/204", Method: "HEAD", ExpectedStatus: 204, Timeout: durPtr(2 * time.Second)},
		{Name: "captive-redirect", Type: config.ProbeHTTP, URL: srv.URL + "/portal", ExpectedStatus: 200, Timeout: durPtr(2 * time.Second)},
		{Name: "status-mismatch", Type: config.ProbeHTTP, URL: srv.URL + "/ok", ExpectedStatus: 204, Timeout: durPtr(2 * time.Second)},
		{Name: "timeout", Type: config.ProbeHTTP, URL: srv.URL + "/slow", Timeout: durPtr(100 * time.Millisecond)},
	}, config.Quorum{Mode: config.QuorumAll})

	cycle := runner.Check(context.Background())
	if cycle.Online {
		t.Fatalf("expected Online=false for quorum=all, got %+v", cycle)
	}
	if cycle.Passed != 2 {
		t.Errorf("passed = %d, want 2; results = %+v", cycle.Passed, cycle.Results)
	}
	if !cycle.Results[0].OK || !cycle.Results[1].OK {
		t.Errorf("expected first two probes to pass: %+v", cycle.Results[:2])
	}
	if cycle.Results[2].OK || !strings.Contains(cycle.Results[2].Error, "302") {
		t.Errorf("expected captive-portal 302 rejection, got %+v", cycle.Results[2])
	}
	if cycle.Results[3].OK || !strings.Contains(cycle.Results[3].Error, "200") {
		t.Errorf("expected status mismatch error, got %+v", cycle.Results[3])
	}
	if cycle.Results[4].OK {
		t.Errorf("expected timeout probe to fail, got %+v", cycle.Results[4])
	}
	if got, _ := seenUserAgent.Load().(string); got != httpUserAgent {
		t.Errorf("User-Agent = %q, want %q", got, httpUserAgent)
	}
}

func TestInterfaceBindingErrorOnNonexistentDevice(t *testing.T) {
	addr := startLocalTCPServer(t)
	runner := NewRunner([]config.ProbeConfig{
		{
			Name:      "bad-iface",
			Type:      config.ProbeTCP,
			Target:    addr,
			Interface: "nonexistent_dev0",
			Family:    config.FamilyIPv4,
			Timeout:   durPtr(time.Second),
		},
	}, config.Quorum{Mode: config.QuorumAny})

	cycle := runner.Check(context.Background())
	if cycle.Online || cycle.Results[0].OK {
		t.Fatalf("expected failure for nonexistent interface, got %+v", cycle)
	}
	if !strings.Contains(cycle.Results[0].Error, "SO_BINDTODEVICE") {
		t.Errorf("expected SO_BINDTODEVICE error, got %q", cycle.Results[0].Error)
	}
}

func TestDNSResolverExemptsLoopbackStubWhenBoundToNonLoopbackInterface(t *testing.T) {
	dnsLoopback := startLocalDNSServer(t, net.ParseIP("192.0.2.1"))

	// Loopback DNS server (e.g. systemd-resolved at 127.0.0.53) must succeed even when a non-loopback
	// interface is configured, whereas a non-loopback DNS server must still attempt SO_BINDTODEVICE.
	runner := NewRunner([]config.ProbeConfig{
		{
			Name:      "dns-loopback-stub",
			Type:      config.ProbeDNS,
			Domain:    "probe.example.test",
			Server:    dnsLoopback,
			Interface: "nonexistent_dev0",
			Family:    config.FamilyIPv4,
			Timeout:   durPtr(2 * time.Second),
		},
		{
			Name:      "dns-remote-bound",
			Type:      config.ProbeDNS,
			Domain:    "probe.example.test",
			Server:    "192.0.2.53:53",
			Interface: "nonexistent_dev0",
			Family:    config.FamilyIPv4,
			Timeout:   durPtr(time.Second),
		},
	}, config.Quorum{Mode: config.QuorumAny})

	cycle := runner.Check(context.Background())
	if !cycle.Results[0].OK {
		t.Errorf("loopback stub DNS failed unexpectedly: %+v", cycle.Results[0])
	}
	if cycle.Results[1].OK || !strings.Contains(cycle.Results[1].Error, "SO_BINDTODEVICE") {
		t.Errorf("expected remote DNS to fail with SO_BINDTODEVICE, got %+v", cycle.Results[1])
	}
}

func TestQuorumModes(t *testing.T) {
	upAddr := startLocalTCPServer(t)
	closedLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen temp: %v", err)
	}
	downAddr := closedLn.Addr().String()
	_ = closedLn.Close()

	probes := []config.ProbeConfig{
		{Name: "p1", Type: config.ProbeTCP, Target: upAddr, Timeout: durPtr(time.Second)},
		{Name: "p2", Type: config.ProbeTCP, Target: upAddr, Timeout: durPtr(time.Second)},
		{Name: "p3", Type: config.ProbeTCP, Target: downAddr, Timeout: durPtr(time.Second)},
	}

	cases := []struct {
		quorum config.Quorum
		want   bool
	}{
		{config.Quorum{Mode: config.QuorumAny}, true},
		{config.Quorum{Mode: config.QuorumCount, Count: 2}, true},
		{config.Quorum{Mode: config.QuorumCount, Count: 3}, false},
		{config.Quorum{Mode: config.QuorumAll}, false},
	}

	for _, tc := range cases {
		cycle := NewRunner(probes, tc.quorum).Check(context.Background())
		if cycle.Online != tc.want {
			t.Errorf("quorum %s: Online = %v, want %v (passed=%d/%d)", tc.quorum, cycle.Online, tc.want, cycle.Passed, cycle.Total)
		}
	}
}
