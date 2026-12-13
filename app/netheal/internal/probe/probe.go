package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/MagicNeko-Project/netheal/internal/config"
)

const (
	httpUserAgent     = "netheal"
	maxDrainBodyBytes = 4096
)

// Result holds the outcome of a single probe execution.
type Result struct {
	Name      string           `json:"name"`
	Type      config.ProbeType `json:"type"`
	Target    string           `json:"target"`
	OK        bool             `json:"ok"`
	Latency   time.Duration    `json:"-"`
	LatencyMs float64          `json:"latency_ms"`
	Error     string           `json:"error,omitempty"`
}

// CycleResult aggregates all probe results and quorum evaluation for one check cycle.
type CycleResult struct {
	Online   bool          `json:"online"`
	Passed   int           `json:"passed"`
	Required int           `json:"required"`
	Total    int           `json:"total"`
	Duration time.Duration `json:"-"`
	Results  []Result      `json:"results"`
}

// Runner executes configured probes concurrently and evaluates quorum.
type Runner struct {
	probes []config.ProbeConfig
	quorum config.Quorum
}

// NewRunner creates a Runner for the validated probe list and quorum policy.
func NewRunner(probes []config.ProbeConfig, quorum config.Quorum) *Runner {
	copied := make([]config.ProbeConfig, len(probes))
	copy(copied, probes)
	return &Runner{
		probes: copied,
		quorum: quorum,
	}
}

// Check runs all configured probes concurrently and returns the aggregated result.
func (r *Runner) Check(ctx context.Context) CycleResult {
	started := time.Now()
	results := make([]Result, len(r.probes))

	var wg sync.WaitGroup
	for i, probeCfg := range r.probes {
		wg.Go(func() {
			results[i] = runSingle(ctx, probeCfg)
		})
	}
	wg.Wait()

	passed := 0
	for _, res := range results {
		if res.OK {
			passed++
		}
	}

	required := r.quorum.Required(len(r.probes))
	return CycleResult{
		Online:   len(r.probes) > 0 && passed >= required,
		Passed:   passed,
		Required: required,
		Total:    len(r.probes),
		Duration: time.Since(started),
		Results:  results,
	}
}

func runSingle(parentCtx context.Context, p config.ProbeConfig) Result {
	timeout := p.TimeoutDuration()
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	started := time.Now()
	var err error
	var target string

	switch p.Type {
	case config.ProbeTCP:
		target = p.Target
		err = runTCP(ctx, p, timeout)
	case config.ProbeDNS:
		target = p.Domain
		if p.Server != "" {
			target = p.Domain + "@" + p.Server
		}
		err = runDNS(ctx, p, timeout)
	case config.ProbeHTTP:
		target = p.URL
		err = runHTTP(ctx, p, timeout)
	default:
		err = fmt.Errorf("unsupported probe type %q", p.Type)
	}

	latency := time.Since(started)
	res := Result{
		Name:      p.Name,
		Type:      p.Type,
		Target:    target,
		OK:        err == nil,
		Latency:   latency,
		LatencyMs: math.Round(float64(latency.Microseconds())/10.0) / 100.0,
	}
	if err != nil {
		res.Error = err.Error()
	}
	return res
}

func newDialer(iface string, timeout time.Duration) *net.Dialer {
	control := bindToDeviceControl(iface)
	dialer := &net.Dialer{
		Timeout: timeout,
		Control: control,
	}
	if control != nil {
		dialer.Resolver = newResolver(iface, "", timeout)
	}
	return dialer
}

func newResolver(iface, overrideServer string, timeout time.Duration) *net.Resolver {
	boundDialer := &net.Dialer{
		Timeout: timeout,
		Control: bindToDeviceControl(iface),
	}
	plainDialer := &net.Dialer{
		Timeout: timeout,
	}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			target := address
			if overrideServer != "" {
				target = overrideServer
			}
			// Do not apply SO_BINDTODEVICE to a non-loopback interface when contacting a local
			// loopback stub resolver (e.g. systemd-resolved at 127.0.0.53:53), which lives on lo.
			if iface != "" && iface != "lo" && isLoopbackAddr(target) {
				return plainDialer.DialContext(ctx, network, target)
			}
			return boundDialer.DialContext(ctx, network, target)
		},
	}
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func tcpNetwork(family config.AddressFamily) string {
	switch family {
	case config.FamilyIPv4:
		return "tcp4"
	case config.FamilyIPv6:
		return "tcp6"
	default:
		return "tcp"
	}
}

func ipNetwork(family config.AddressFamily) string {
	switch family {
	case config.FamilyIPv4:
		return "ip4"
	case config.FamilyIPv6:
		return "ip6"
	default:
		return "ip"
	}
}

func runTCP(ctx context.Context, p config.ProbeConfig, timeout time.Duration) error {
	dialer := newDialer(p.Interface, timeout)
	conn, err := dialer.DialContext(ctx, tcpNetwork(p.Family), p.Target)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

func runDNS(ctx context.Context, p config.ProbeConfig, timeout time.Duration) error {
	resolver := net.DefaultResolver
	if p.Server != "" || p.Interface != "" {
		resolver = newResolver(p.Interface, p.Server, timeout)
	}

	ips, err := resolver.LookupIP(ctx, ipNetwork(p.Family), p.Domain)
	if err != nil {
		return err
	}
	if len(ips) == 0 {
		return errors.New("dns lookup returned no IP addresses")
	}
	return nil
}

func runHTTP(ctx context.Context, p config.ProbeConfig, timeout time.Duration) error {
	dialer := newDialer(p.Interface, timeout)
	netName := tcpNetwork(p.Family)

	transport := &http.Transport{
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, netName, addr)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	method := p.Method
	if method == "" {
		method = http.MethodGet
	}

	req, err := http.NewRequestWithContext(ctx, method, p.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", httpUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBodyBytes))

	if p.ExpectedStatus == 0 {
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("unexpected HTTP status %d (expected 2xx)", resp.StatusCode)
		}
		return nil
	}
	if resp.StatusCode != p.ExpectedStatus {
		return fmt.Errorf("unexpected HTTP status %d (expected %d)", resp.StatusCode, p.ExpectedStatus)
	}
	return nil
}
