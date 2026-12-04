package mcp

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

var blockedMetadataHosts = []string{
	"169.254.169.254",
	"metadata.google.internal",
	"100.100.100.200",
}

var blockedInternalSuffixes = []string{
	".localhost",
	".local",
	".internal",
	".svc",
	".cluster.local",
}

// AllowLocalhostFromEnv determines whether loopback and private network MCP endpoints are permitted.
// Reads MCP_ALLOW_LOCALHOST if explicitly set; otherwise enables localhost only in local/development environments.
func AllowLocalhostFromEnv() bool {
	if raw := strings.TrimSpace(os.Getenv("MCP_ALLOW_LOCALHOST")); raw != "" {
		switch strings.ToLower(raw) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	env := strings.ToLower(strings.TrimSpace(os.Getenv("ARDA_ENV")))
	return env == "" || env == "development" || env == "local" || env == "local-k3d"
}

// ValidateEndpoint checks whether a server URL is safe from SSRF attacks against cloud metadata or forbidden networks.
func ValidateEndpoint(rawURL string, allowLocalhost bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%w: endpoint is empty", ErrInvalidEndpoint)
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: malformed URL: %v", ErrInvalidEndpoint, err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported scheme %q, only http and https are allowed", ErrInvalidEndpoint, scheme)
	}

	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return fmt.Errorf("%w: missing host in URL", ErrInvalidEndpoint)
	}

	// 1. Explicit metadata service block
	for _, blocked := range blockedMetadataHosts {
		if hostname == blocked {
			return fmt.Errorf("%w: access to cloud metadata service (%s) is forbidden", ErrSSRFBlocked, hostname)
		}
	}

	// 2. Check IP addresses
	ip := net.ParseIP(hostname)
	if ip != nil {
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return fmt.Errorf("%w: access to link-local address (%s) is forbidden", ErrSSRFBlocked, ip.String())
		}
		if ip.IsUnspecified() {
			return fmt.Errorf("%w: access to unspecified address (%s) is forbidden", ErrSSRFBlocked, ip.String())
		}
		if !allowLocalhost && (ip.IsLoopback() || ip.IsPrivate()) {
			return fmt.Errorf("%w: access to private or loopback address (%s) is forbidden in production", ErrSSRFBlocked, ip.String())
		}
		return nil
	}

	if !allowLocalhost {
		if hostname == "localhost" {
			return fmt.Errorf("%w: access to localhost is forbidden in production", ErrSSRFBlocked)
		}
		for _, suffix := range blockedInternalSuffixes {
			if strings.HasSuffix(hostname, suffix) {
				return fmt.Errorf("%w: access to internal hostname (%s) is forbidden in production", ErrSSRFBlocked, hostname)
			}
		}
	}

	return nil
}
