package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	kithttputil "github.com/anatolykoptev/go-kit/httputil"
)

// ErrUnsafeURL marks a URL refused before any fetcher saw it: a non-http(s)
// scheme, embedded credentials, a loopback/private/link-local/CGNAT/multicast/
// unspecified address, or a host that can only be internal (single label,
// localhost, numeric-TLD / alt-encoded IP).
var ErrUnsafeURL = errors.New("unsafe URL")

// fetchGuardDNSTimeout bounds the resolve step of the fetch-entry guard.
const fetchGuardDNSTimeout = 3 * time.Second

// ValidateResultURL is the syntactic, no-DNS gate for a URL that came from an
// external engine. It runs once per result where engine results are merged
// (fuseRRF), so a bad URL never reaches the ranker, the fetchers, the research
// library or the caller.
//
// No DNS here on purpose: it would add a lookup per result (dozens per query)
// to a stage that does not fetch, and a name that resolves publicly now can
// resolve privately at fetch time (DNS rebinding) — a verdict taken at ingest
// is a snapshot, not a guarantee. The resolve-time check lives at the fetch
// entry (checkFetchURL); the connect-time check lives in the fetchers' dialers
// (go-engine wires go-kit DenyBlockedAddress into the go-stealth clients).
//
// The IP policy is go-kit's IsBlockedIP, not a second copy.
func ValidateResultURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: unparseable: %w", ErrUnsafeURL, err)
	}
	if s := strings.ToLower(u.Scheme); s != "http" && s != "https" {
		return fmt.Errorf("%w: scheme %q not allowed", ErrUnsafeURL, u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: userinfo not allowed", ErrUnsafeURL)
	}
	// A trailing dot is the absolute-name form ("localhost.", "127.0.0.1.");
	// resolvers treat it as the same host, so judge the host without it.
	host := strings.TrimRight(u.Hostname(), ".")
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrUnsafeURL)
	}
	if strings.Contains(host, "%") {
		return fmt.Errorf("%w: zoned address %q", ErrUnsafeURL, host)
	}
	if addr, perr := netip.ParseAddr(host); perr == nil {
		if kithttputil.IsBlockedIP(net.IP(addr.AsSlice())) {
			return fmt.Errorf("%w: blocked address %s", ErrUnsafeURL, addr)
		}
		return nil
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return fmt.Errorf("%w: localhost %q", ErrUnsafeURL, host)
	}
	dot := strings.LastIndexByte(lower, '.')
	if dot < 0 {
		return fmt.Errorf("%w: single-label host %q", ErrUnsafeURL, host)
	}
	// A real TLD is never numeric. A numeric or 0x-hex last label is a
	// non-canonical IPv4 ("127.1", "0x7f.1", "017700000001") that glibc-style
	// resolvers still read as an address.
	if last := lower[dot+1:]; isAllDigits(last) || strings.HasPrefix(last, "0x") {
		return fmt.Errorf("%w: host %q looks like a non-canonical IP", ErrUnsafeURL, host)
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// checkFetchURL is the fetch-entry guard: ValidateResultURL, then go-kit's
// resolve-time CheckRawURL (every resolved address must pass IsBlockedIP).
// It fails closed: a host this process cannot resolve is refused too, because
// a split-horizon name that only ox-browser/renderer resolve (to a private
// address) is exactly the case a local lookup would otherwise wave through.
func checkFetchURL(ctx context.Context, raw string) error {
	if err := ValidateResultURL(raw); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, fetchGuardDNSTimeout)
	defer cancel()
	if err := kithttputil.CheckRawURL(ctx, raw); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsafeURL, err)
	}
	return nil
}

// fetchURLGuard is the seam tests swap; production always runs checkFetchURL.
var fetchURLGuard = checkFetchURL

// guardFetchURL is called at the top of every shared fetch entry
// (FetchURLContent, FetchRawContent) — before the cache, ox-browser /read,
// ox-browser /fetch(-smart), browser render and the go-stealth tiers.
func guardFetchURL(ctx context.Context, raw string) error {
	err := fetchURLGuard(ctx, raw)
	if err == nil {
		return nil
	}
	reg.Incr(MetricFetchURLBlocked)
	slog.Warn("fetch: unsafe URL refused", slog.String("url", raw), slog.Any("error", err))
	return err
}

// dropUnsafeResultURL reports whether an engine result URL must be dropped at
// ingest, counting and logging each drop.
func dropUnsafeResultURL(raw string) bool {
	err := ValidateResultURL(raw)
	if err == nil {
		return false
	}
	reg.Incr(MetricResultURLDropped)
	slog.Warn("collect: unsafe result URL dropped", slog.String("url", raw), slog.Any("error", err))
	return true
}
