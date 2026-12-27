package caddy_cloudflare_ip

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
)

const (
	defaultIPv4URL = "https://www.cloudflare.com/ips-v4"
	defaultIPv6URL = "https://www.cloudflare.com/ips-v6"

	defaultInterval = time.Hour
)

// CloudflareIPRange provides a range of IP address prefixes (CIDRs) retrieved from cloudflare.
type CloudflareIPRange struct {
	// refresh Interval
	Interval caddy.Duration `json:"interval,omitempty"`
	// request Timeout
	Timeout caddy.Duration `json:"timeout,omitempty"`

	// Holds the parsed CIDR ranges.
	ranges []netip.Prefix

	// lock guards ranges.
	lock sync.RWMutex

	ctx    caddy.Context
	logger *zap.Logger

	// url overrides for testing; empty means use the defaults.
	ipv4URL string
	ipv6URL string

	// client is used for fetching; nil means http.DefaultClient.
	client *http.Client
}

func init() {
	caddy.RegisterModule(&CloudflareIPRange{})
}

// CaddyModule returns the Caddy module information.
func (*CloudflareIPRange) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.ip_sources.cloudflare",
		New: func() caddy.Module { return new(CloudflareIPRange) },
	}
}

func (s *CloudflareIPRange) log() *zap.Logger {
	if s.logger != nil {
		return s.logger
	}
	return caddy.Log()
}

func (s *CloudflareIPRange) ipv4() string {
	if s.ipv4URL != "" {
		return s.ipv4URL
	}
	return defaultIPv4URL
}

func (s *CloudflareIPRange) ipv6() string {
	if s.ipv6URL != "" {
		return s.ipv6URL
	}
	return defaultIPv6URL
}

func (s *CloudflareIPRange) httpClient() *http.Client {
	if s.client != nil {
		return s.client
	}
	return http.DefaultClient
}

// getContext returns a cancelable context, with a timeout if configured.
func (s *CloudflareIPRange) getContext() (context.Context, context.CancelFunc) {
	parent := s.ctx.Context
	if parent == nil {
		parent = context.Background()
	}
	if s.Timeout > 0 {
		return context.WithTimeout(parent, time.Duration(s.Timeout))
	}
	return context.WithCancel(parent)
}

func (s *CloudflareIPRange) fetch(rawURL string) ([]netip.Prefix, error) {
	ctx, cancel := s.getContext()
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request for %s: %w", rawURL, err)
	}

	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching %s: unexpected status %s", rawURL, resp.Status)
	}

	scanner := bufio.NewScanner(resp.Body)
	var prefixes []netip.Prefix
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		prefix, err := caddyhttp.CIDRExpressionToPrefix(line)
		if err != nil {
			return nil, fmt.Errorf("parsing IP range from %s: %w", rawURL, err)
		}
		prefixes = append(prefixes, prefix)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading %s: %w", rawURL, err)
	}
	return prefixes, nil
}

func (s *CloudflareIPRange) getPrefixes() ([]netip.Prefix, error) {
	var fullPrefixes []netip.Prefix

	// fetch ipv4 list
	prefixes, err := s.fetch(s.ipv4())
	if err != nil {
		return nil, err
	}
	fullPrefixes = append(fullPrefixes, prefixes...)

	// fetch ipv6 list
	prefixes, err = s.fetch(s.ipv6())
	if err != nil {
		return nil, err
	}
	fullPrefixes = append(fullPrefixes, prefixes...)

	return fullPrefixes, nil
}

// Provision fetches the initial IP ranges synchronously so they are ready
// when requests start being handled, as required by the IPRangeSource
// contract. If the initial fetch fails, provisioning fails rather than
// silently running with an empty (untrusted) proxy list. Subsequent
// refreshes run in the background and keep the previous list on failure.
func (s *CloudflareIPRange) Provision(ctx caddy.Context) error {
	s.ctx = ctx
	s.logger = ctx.Logger()

	if s.Timeout < 0 {
		return fmt.Errorf("timeout must not be negative: %s", time.Duration(s.Timeout))
	}
	if s.Interval < 0 {
		return fmt.Errorf("interval must not be negative: %s", time.Duration(s.Interval))
	}
	if s.Interval == 0 {
		s.Interval = caddy.Duration(defaultInterval)
	}

	prefixes, err := s.getPrefixes()
	if err != nil {
		return fmt.Errorf("initial fetch of Cloudflare IP ranges: %w", err)
	}
	s.ranges = prefixes
	s.log().Info("loaded Cloudflare IP ranges", zap.Int("ranges", len(prefixes)))

	go s.refreshLoop()
	return nil
}

// Validate implements caddy.Validator.
func (s *CloudflareIPRange) Validate() error {
	if s.Timeout < 0 {
		return fmt.Errorf("timeout must not be negative: %s", time.Duration(s.Timeout))
	}
	if s.Interval < 0 {
		return fmt.Errorf("interval must not be negative: %s", time.Duration(s.Interval))
	}
	return nil
}

func (s *CloudflareIPRange) refreshLoop() {
	ticker := time.NewTicker(time.Duration(s.Interval))
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			// Fetch outside the lock so GetIPRanges is never blocked
			// on network I/O. On failure the previous list is kept.
			fullPrefixes, err := s.getPrefixes()
			if err != nil {
				// A canceled context means we are shutting down, not a
				// fetch failure worth warning about: selects races
				// between ticker.C and ctx.Done() at shutdown.
				if s.ctx.Err() == nil {
					s.log().Warn("failed to refresh Cloudflare IP ranges; keeping previous list",
						zap.Error(err))
				}
				continue
			}

			s.lock.Lock()
			s.ranges = fullPrefixes
			s.lock.Unlock()
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *CloudflareIPRange) GetIPRanges(_ *http.Request) []netip.Prefix {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.ranges
}

// UnmarshalCaddyfile implements caddyfile.Unmarshaler.
//
//	cloudflare {
//	   interval val
//	   timeout val
//	}
func (m *CloudflareIPRange) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next() // Skip module name.

	// No same-line options are supported
	if d.NextArg() {
		return d.ArgErr()
	}

	for nesting := d.Nesting(); d.NextBlock(nesting); {
		switch d.Val() {
		case "interval":
			if !d.NextArg() {
				return d.ArgErr()
			}
			val, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return err
			}
			m.Interval = caddy.Duration(val)
		case "timeout":
			if !d.NextArg() {
				return d.ArgErr()
			}
			val, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return err
			}
			m.Timeout = caddy.Duration(val)
		default:
			return d.ArgErr()
		}
	}

	return nil
}

// interface guards
var (
	_ caddy.Module            = (*CloudflareIPRange)(nil)
	_ caddy.Provisioner       = (*CloudflareIPRange)(nil)
	_ caddy.Validator         = (*CloudflareIPRange)(nil)
	_ caddyfile.Unmarshaler   = (*CloudflareIPRange)(nil)
	_ caddyhttp.IPRangeSource = (*CloudflareIPRange)(nil)
)
