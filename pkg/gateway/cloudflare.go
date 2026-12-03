package gateway

import "context"

// TunnelRef identifies a Cloudflare tunnel. Once a tunnel exists the reconciler
// tracks it by ID, so a slow or ambiguous name lookup can never re-provision or
// delete the wrong tunnel.
type TunnelRef struct {
	ID   string
	Name string
}

// CloudflareProvisioner is the only seam between the Gateway reconcilers and
// the Cloudflare API. Reconcilers depend on this interface, so every test runs
// against a fake and no test reaches the real API.
type CloudflareProvisioner interface {
	// EnsureTunnel returns the ID of the tunnel called tunnelName, creating it
	// when it does not exist.
	EnsureTunnel(ctx context.Context, tunnelName string) (string, error)
	// DeleteTunnel removes the tunnel called tunnelName, succeeding when it is
	// already gone.
	DeleteTunnel(ctx context.Context, tunnelName string) error
	// ListTunnels returns every tunnel in the account.
	ListTunnels(ctx context.Context) ([]TunnelRef, error)
	// TunnelToken returns the connector token of tunnelID.
	TunnelToken(ctx context.Context, tunnelID string) (string, error)
	// TunnelDomain is the CNAME target of tunnelID.
	TunnelDomain(tunnelID string) string
	// SetCatchAll points the whole tunnel at proxyTarget, keeping a trailing
	// 404 rule.
	SetCatchAll(ctx context.Context, tunnelID string, proxyTarget string) error
	// EnsureDNS creates or updates the proxied record and the ownership TXT
	// record of every hostname.
	EnsureDNS(ctx context.Context, tunnelID string, hostnames []string) error
	// DeleteDNS removes the records of hostnames this controller owns.
	DeleteDNS(ctx context.Context, hostnames []string) error
	// SweepOrphanDNS removes ownership records whose hostname is not in
	// liveHostnames.
	SweepOrphanDNS(ctx context.Context, liveHostnames []string) error
}

// NoopProvisioner satisfies CloudflareProvisioner without touching Cloudflare.
// It is the placeholder the controller registers until it has an API client,
// and the base the test fake overrides.
type NoopProvisioner struct{}

func (NoopProvisioner) EnsureTunnel(context.Context, string) (string, error) { return "", nil }

func (NoopProvisioner) DeleteTunnel(context.Context, string) error { return nil }

func (NoopProvisioner) ListTunnels(context.Context) ([]TunnelRef, error) { return nil, nil }

func (NoopProvisioner) TunnelToken(context.Context, string) (string, error) { return "", nil }

func (NoopProvisioner) TunnelDomain(string) string { return "" }

func (NoopProvisioner) SetCatchAll(context.Context, string, string) error { return nil }

func (NoopProvisioner) EnsureDNS(context.Context, string, []string) error { return nil }

func (NoopProvisioner) DeleteDNS(context.Context, []string) error { return nil }

func (NoopProvisioner) SweepOrphanDNS(context.Context, []string) error { return nil }
