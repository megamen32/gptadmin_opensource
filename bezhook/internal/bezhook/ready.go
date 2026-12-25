package bezhook

import (
	"context"
	"errors"
	"net"
	"os"
	"time"
)

const (
	nameLimit    = 20 * time.Second
	nameInterval = time.Second
	nameTimeout  = 2 * time.Second
	nameFailures = 2 // answers that say nothing about the name
)

// awaitPublicName waits until a new hostname resolves on the public Internet.
// It asks a public resolver directly, never the one of this computer: that one
// would remember "no such host" and keep the link closed here long after it
// opened for everyone else. A resolver that cannot be reached ends the wait.
// BEZHOOK_DNS names another resolver as host:port, or "off".
func awaitPublicName(ctx context.Context, host string) {
	server := os.Getenv("BEZHOOK_DNS")
	switch server {
	case "off":
		return
	case "":
		server = "1.1.1.1:53"
	}
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server)
	}}
	ctx, cancel := context.WithTimeout(ctx, nameLimit)
	defer cancel()
	for failures := 0; failures < nameFailures; {
		if nameKnown(ctx, resolver, host, &failures) || !sleepCtx(ctx, nameInterval) {
			return
		}
	}
}

func nameKnown(ctx context.Context, resolver *net.Resolver, host string, failures *int) bool {
	ctx, cancel := context.WithTimeout(ctx, nameTimeout)
	defer cancel()
	addrs, err := resolver.LookupIP(ctx, "ip4", host+".")
	var dns *net.DNSError
	if err != nil && !(errors.As(err, &dns) && dns.IsNotFound) {
		*failures++
	}
	return len(addrs) > 0
}
