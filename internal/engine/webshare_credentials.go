package engine

import "github.com/anatolykoptev/go-kit/env"

// WebshareRotatingCredentials is the shared view of the Webshare rotating
// gateway credentials read from the environment.
type WebshareRotatingCredentials struct {
	Username string
	Password string
}

// ReadWebshareRotatingCredentials reads the rotating-gateway credentials without
// deciding how the caller should degrade when they are incomplete.
func ReadWebshareRotatingCredentials() WebshareRotatingCredentials {
	return WebshareRotatingCredentials{
		Username: env.Str("WEBSHARE_PROXY_USERNAME", ""),
		Password: env.Str("WEBSHARE_PROXY_PASSWORD", ""),
	}
}

// Complete reports whether both credential parts needed by the rotating gateway
// are present.
func (c WebshareRotatingCredentials) Complete() bool {
	return c.Username != "" && c.Password != ""
}
