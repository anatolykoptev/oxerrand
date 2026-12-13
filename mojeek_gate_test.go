package main

import "testing"

// TestResolveMojeekEnabled pins the auto-gate coupling: Mojeek is enabled if and
// only if a residential webshare proxy is configured AND active. There is no
// separate manual Mojeek flag — its enablement derives entirely from the proxy
// tier, per the operator coupling "residential webshare configured ⇒ mojeek on".
//
// Mojeek's block from our datacenter egress IP is per-network (lighttpd 403,
// served before TLS/headers). A datacenter webshare proxy shares the same DC
// reputation class, so it does NOT unblock Mojeek — only a residential exit IP
// works. Hence the gate requires BOTH a live pool AND the residential marker.
//
// Falsification: drop the residential term and the
// "datacenter-only proxy → off" case goes RED.
func TestResolveMojeekEnabled(t *testing.T) {
	cases := []struct {
		name            string
		proxyConfigured bool
		residential     bool
		want            bool
	}{
		{"no proxy, not residential", false, false, false},
		{"no proxy, residential marker set (no pool)", false, true, false},
		{"datacenter proxy only (not residential)", true, false, false},
		{"residential proxy configured + active", true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveMojeekEnabled(tc.proxyConfigured, tc.residential)
			if got != tc.want {
				t.Errorf("resolveMojeekEnabled(proxy=%v, residential=%v) = %v; want %v",
					tc.proxyConfigured, tc.residential, got, tc.want)
			}
		})
	}
}
