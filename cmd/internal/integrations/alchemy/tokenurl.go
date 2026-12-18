package alchemy

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// checkTokenURL refuses to send the workload token in cleartext off the
// cluster. https is always fine. Plain http is fine to loopback, or to a
// cluster-local Service: a bare name, or one ending in .svc or .cluster.local.
func checkTokenURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("alchemy: alchemy URL %q: %w", raw, err)
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	switch {
	case u.Scheme == "https",
		u.Scheme == "http" && (host == "localhost" || (ip != nil && ip.IsLoopback())),
		u.Scheme == "http" && ip == nil && (!strings.Contains(host, ".") || strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".cluster.local")):
		return nil
	}
	return fmt.Errorf("alchemy: GALAXY_ALCHEMY_TOKEN_FILE sends a bearer token, so %q must use https unless it names loopback or a cluster-local Service", raw)
}
