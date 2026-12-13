package engine

import (
	"errors"
	"testing"

	"github.com/anatolykoptev/go-engine/websearch"
	stealth "github.com/anatolykoptev/go-stealth"
)

// go-stealth >= v1.26 rejects an unknown non-empty TLS profile name with
// ErrUnknownTLSProfile (empty = default). go-search names no profile itself —
// every stealth client is built with the default — but go-engine's websearch
// UA fallback names ProfileChrome131 and the fleet's account service states
// names in leases. This pins that the names in play still resolve, and that
// the check is live (a bogus name must fail).
func TestStealthProfilesInPlayResolve(t *testing.T) {
	names := map[string]stealth.TLSProfile{
		"default (empty)":                         "",
		"go-engine websearch UA fallback":         stealth.ProfileChrome131,
		"go-stealth default (BuiltinProfiles[0])": stealth.BuiltinProfiles[0].TLSProfile,
	}
	for what, p := range names {
		c, err := stealth.NewClient(stealth.WithProfile(p))
		if err != nil {
			t.Errorf("%s: profile %q no longer resolves: %v", what, p, err)
			continue
		}
		c.CloseIdleConnections()
	}
	if _, err := stealth.NewClient(stealth.WithProfile("chrome_999")); !errors.Is(err, stealth.ErrUnknownTLSProfile) {
		t.Fatalf("control: unknown profile must fail with ErrUnknownTLSProfile, got %v", err)
	}
	// The UA go-engine derives from that name must exist (empty UA = name unmapped).
	if ua := websearch.ChromeHeadersFor(nil)["user-agent"]; ua == "" {
		t.Fatal("websearch.ChromeHeadersFor(nil) has no User-Agent: its fallback profile name no longer maps")
	}
}
