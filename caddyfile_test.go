package caddy_cloudflare_ip

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"go.uber.org/zap"
)

func testDefault(t *testing.T, input string) {
	t.Helper()

	d := caddyfile.NewTestDispenser(input)

	r := CloudflareIPRange{}
	if err := r.UnmarshalCaddyfile(d); err != nil {
		t.Errorf("unmarshal error for %q: %v", input, err)
	}

	// Point at local test servers so Provision does not hit the network.
	v4, v6 := ipListServers(t, "173.245.48.0/20\n", "2400:cb00::/32\n")
	r.ipv4URL = v4.URL
	r.ipv6URL = v6.URL

	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	defer cancel()
	r.logger = zap.NewNop()

	if err := r.Provision(ctx); err != nil {
		t.Errorf("error provisioning %q: %v", input, err)
	}
	if got := r.GetIPRanges(nil); len(got) != 2 {
		t.Errorf("expected 2 ranges after provision, got %d", len(got))
	}
}

func TestDefault(t *testing.T) {
	testDefault(t, `cloudflare`)
	testDefault(t, `cloudflare { }`)
}

func TestUnmarshal(t *testing.T) {
	input := `
	cloudflare {
		interval 1.5h
		timeout 30s
	}`

	d := caddyfile.NewTestDispenser(input)

	r := CloudflareIPRange{}
	err := r.UnmarshalCaddyfile(d)
	if err != nil {
		t.Errorf("unmarshal error: %v", err)
	}

	expectedInterval := caddy.Duration(90 * time.Minute)
	if expectedInterval != r.Interval {
		t.Errorf("incorrect interval: expected %v, got %v", expectedInterval, r.Interval)
	}

	expectedTimeout := caddy.Duration(30 * time.Second)
	if expectedTimeout != r.Timeout {
		t.Errorf("incorrect timeout: expected %v, got %v", expectedTimeout, r.Timeout)
	}
}

// Simulates being nested in another block.
func TestUnmarshalNested(t *testing.T) {
	input := `{
				cloudflare {
					interval 1.5h
					timeout 30s
				}
				other_module 10h
			}`

	d := caddyfile.NewTestDispenser(input)

	// Enter the outer block.
	d.Next()
	d.NextBlock(d.Nesting())

	r := CloudflareIPRange{}
	err := r.UnmarshalCaddyfile(d)
	if err != nil {
		t.Errorf("unmarshal error: %v", err)
	}

	expectedInterval := caddy.Duration(90 * time.Minute)
	if expectedInterval != r.Interval {
		t.Errorf("incorrect interval: expected %v, got %v", expectedInterval, r.Interval)
	}

	expectedTimeout := caddy.Duration(30 * time.Second)
	if expectedTimeout != r.Timeout {
		t.Errorf("incorrect timeout: expected %v, got %v", expectedTimeout, r.Timeout)
	}

	d.Next()
	if d.Val() != "other_module" {
		t.Errorf("cursor at unexpected position, expected 'other_module', got %v", d.Val())
	}
}

func TestUnmarshalUnknownOption(t *testing.T) {
	input := `cloudflare {
		bogus 1h
	}`

	d := caddyfile.NewTestDispenser(input)

	r := CloudflareIPRange{}
	if err := r.UnmarshalCaddyfile(d); err == nil {
		t.Error("expected error for unknown option, got nil")
	}
}

func TestProvisionFailsOnInitialFetchError(t *testing.T) {
	v4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(v4.Close)

	v6 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "2400:cb00::/32\n")
	}))
	t.Cleanup(v6.Close)

	r := CloudflareIPRange{ipv4URL: v4.URL, ipv6URL: v6.URL, logger: zap.NewNop()}

	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	defer cancel()

	if err := r.Provision(ctx); err == nil {
		t.Error("expected Provision to fail when initial fetch fails, got nil")
	}
}

func TestValidate(t *testing.T) {
	if err := (&CloudflareIPRange{Interval: caddy.Duration(-time.Hour)}).Validate(); err == nil {
		t.Error("expected error for negative interval")
	}
	if err := (&CloudflareIPRange{Timeout: caddy.Duration(-time.Second)}).Validate(); err == nil {
		t.Error("expected error for negative timeout")
	}
	if err := (&CloudflareIPRange{}).Validate(); err != nil {
		t.Errorf("unexpected error for zero values: %v", err)
	}
}

func TestFetchNon200Status(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)

	r := &CloudflareIPRange{logger: zap.NewNop()}
	r.ctx = testContext(t)

	if _, err := r.fetch(srv.URL); err == nil {
		t.Error("expected error for non-200 status, got nil")
	} else if !strings.Contains(err.Error(), "403") {
		t.Errorf("expected error to mention status 403, got: %v", err)
	}
}

func TestFetchInvalidCIDR(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "not-a-cidr\n")
	}))
	t.Cleanup(srv.Close)

	r := &CloudflareIPRange{logger: zap.NewNop()}
	r.ctx = testContext(t)

	if _, err := r.fetch(srv.URL); err == nil {
		t.Error("expected error for invalid CIDR, got nil")
	}
}

func TestRefreshKeepsPreviousListOnFailure(t *testing.T) {
	var fail atomic.Bool

	v4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, "173.245.48.0/20\n")
	}))
	t.Cleanup(v4.Close)

	v6 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "2400:cb00::/32\n")
	}))
	t.Cleanup(v6.Close)

	r := &CloudflareIPRange{
		Interval: caddy.Duration(50 * time.Millisecond),
		ipv4URL:  v4.URL,
		ipv6URL:  v6.URL,
		logger:   zap.NewNop(),
	}

	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	defer cancel()

	if err := r.Provision(ctx); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if got := len(r.GetIPRanges(nil)); got != 2 {
		t.Fatalf("expected 2 ranges after provision, got %d", got)
	}

	// Now make the IPv4 endpoint fail; refreshes should keep the old list.
	fail.Store(true)
	time.Sleep(200 * time.Millisecond)

	if got := len(r.GetIPRanges(nil)); got != 2 {
		t.Errorf("expected previous list to be kept after failed refresh, got %d ranges", got)
	}
}

// ipListServers starts two local servers serving the given IPv4/IPv6 lists.
func ipListServers(t *testing.T, v4Body, v6Body string) (*httptest.Server, *httptest.Server) {
	t.Helper()

	v4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, v4Body)
	}))
	t.Cleanup(v4.Close)

	v6 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, v6Body)
	}))
	t.Cleanup(v6.Close)

	return v4, v6
}

func testContext(t *testing.T) caddy.Context {
	t.Helper()
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	t.Cleanup(cancel)
	return ctx
}
