package main

import (
	"fmt"
	"net"
)

// checkBind validates the listener hosts. With requireLoopback set (a local,
// unauthenticated run), every listener must name a loopback address
// explicitly: an empty host binds all interfaces, so it is refused too.
func checkBind(requireLoopback bool, hosts map[string]string) error {
	if !requireLoopback {
		return nil
	}
	for name, host := range hosts {
		if !isLoopbackHost(host) {
			return fmt.Errorf("REQUIRE_LOOPBACK=true: %s=%q is not a loopback address", name, host)
		}
	}
	return nil
}

// isLoopbackHost accepts only a literal loopback IP: a name such as
// "localhost" is resolved later by the listener and could map elsewhere.
func isLoopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
