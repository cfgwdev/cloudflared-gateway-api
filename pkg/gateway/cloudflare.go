package gateway

import (
	"context"
	"sort"
	"strings"

	cloudflarecontroller "github.com/cfgwdev/cloudflared-gateway-api/pkg/cloudflare-controller"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/exposure"
	"github.com/cloudflare/cloudflare-go"
	"github.com/go-logr/logr"
)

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
	// CleanupTunnelConnections drops the stale connections of tunnel, which is
	// what lets a tunnel whose connector just stopped be deleted.
	CleanupTunnelConnections(ctx context.Context, tunnel TunnelRef) error
	// DeleteTunnel removes the tunnel called tunnelName, succeeding when it is
	// already gone.
	DeleteTunnel(ctx context.Context, tunnelName string) error
	// ListTunnels returns every tunnel in the account.
	ListTunnels(ctx context.Context) ([]TunnelRef, error)
	// TunnelToken returns the connector token of tunnel.
	TunnelToken(ctx context.Context, tunnel TunnelRef) (string, error)
	// TunnelDomain is the CNAME target of tunnel.
	TunnelDomain(tunnel TunnelRef) string
	// SetCatchAll points the whole tunnel at proxyTarget, keeping a trailing
	// 404 rule.
	SetCatchAll(ctx context.Context, tunnel TunnelRef, proxyTarget string) error
	// EnsureDNS creates or updates the proxied record and the ownership TXT
	// record of every hostname.
	EnsureDNS(ctx context.Context, tunnel TunnelRef, hostnames []string) error
	// DeleteDNS removes the records of hostnames this controller owns.
	DeleteDNS(ctx context.Context, tunnel TunnelRef, hostnames []string) error
	// SweepOrphanDNS removes ownership records whose hostname is not in
	// liveHostnames.
	SweepOrphanDNS(ctx context.Context, liveHostnames []string) error
}

// NoopProvisioner satisfies CloudflareProvisioner without touching Cloudflare.
// It is the placeholder the controller registers until it has an API client,
// and the base the test fake overrides.
type NoopProvisioner struct{}

func (NoopProvisioner) EnsureTunnel(context.Context, string) (string, error) { return "", nil }

func (NoopProvisioner) CleanupTunnelConnections(context.Context, TunnelRef) error { return nil }

func (NoopProvisioner) DeleteTunnel(context.Context, string) error { return nil }

func (NoopProvisioner) ListTunnels(context.Context) ([]TunnelRef, error) { return nil, nil }

func (NoopProvisioner) TunnelToken(context.Context, TunnelRef) (string, error) { return "", nil }

func (NoopProvisioner) TunnelDomain(TunnelRef) string { return "" }

func (NoopProvisioner) SetCatchAll(context.Context, TunnelRef, string) error { return nil }

func (NoopProvisioner) EnsureDNS(context.Context, TunnelRef, []string) error { return nil }

func (NoopProvisioner) DeleteDNS(context.Context, TunnelRef, []string) error { return nil }

func (NoopProvisioner) SweepOrphanDNS(context.Context, []string) error { return nil }

// cloudflareProvisioner drives the Cloudflare API. Every call funnels through
// the helpers of pkg/cloudflare-controller, so the tunnel and DNS semantics stay
// in one place and this type only assembles tunnel identity.
type cloudflareProvisioner struct {
	logger             logr.Logger
	cfClient           *cloudflare.API
	accountID          string
	dnsCommentTemplate string
}

// NewCloudflareProvisioner returns the Cloudflare-backed provisioner.
func NewCloudflareProvisioner(logger logr.Logger, cfClient *cloudflare.API, accountID string, dnsCommentTemplate string) CloudflareProvisioner {
	return &cloudflareProvisioner{
		logger:             logger,
		cfClient:           cfClient,
		accountID:          accountID,
		dnsCommentTemplate: dnsCommentTemplate,
	}
}

func (p *cloudflareProvisioner) EnsureTunnel(ctx context.Context, tunnelName string) (string, error) {
	return cloudflarecontroller.GetTunnelIdFromTunnelName(ctx, p.logger, p.cfClient, tunnelName, p.accountID)
}

func (p *cloudflareProvisioner) CleanupTunnelConnections(ctx context.Context, tunnel TunnelRef) error {
	if tunnel.ID == "" {
		return nil
	}
	return p.cfClient.CleanupTunnelConnections(ctx, cloudflare.AccountIdentifier(p.accountID), tunnel.ID)
}

func (p *cloudflareProvisioner) DeleteTunnel(ctx context.Context, tunnelName string) error {
	return cloudflarecontroller.DeleteTunnelByName(ctx, p.logger, p.cfClient, tunnelName, p.accountID)
}

func (p *cloudflareProvisioner) ListTunnels(ctx context.Context) ([]TunnelRef, error) {
	tunnels, err := cloudflarecontroller.ListTunnelsByName(ctx, p.logger, p.cfClient, p.accountID)
	if err != nil {
		return nil, err
	}
	refs := make([]TunnelRef, 0, len(tunnels))
	for _, tunnel := range tunnels {
		refs = append(refs, TunnelRef{ID: tunnel.ID, Name: tunnel.Name})
	}
	return refs, nil
}

func (p *cloudflareProvisioner) TunnelToken(ctx context.Context, tunnel TunnelRef) (string, error) {
	return p.client(tunnel).FetchTunnelToken(ctx)
}

func (p *cloudflareProvisioner) TunnelDomain(tunnel TunnelRef) string {
	return p.client(tunnel).TunnelDomain()
}

func (p *cloudflareProvisioner) SetCatchAll(ctx context.Context, tunnel TunnelRef, proxyTarget string) error {
	return p.client(tunnel).SetCatchAll(ctx, proxyTarget)
}

func (p *cloudflareProvisioner) EnsureDNS(ctx context.Context, tunnel TunnelRef, hostnames []string) error {
	return p.client(tunnel).SyncDNS(ctx, exposuresFor(hostnames))
}

func (p *cloudflareProvisioner) DeleteDNS(ctx context.Context, tunnel TunnelRef, hostnames []string) error {
	return p.client(tunnel).DeleteDNS(ctx, hostnames)
}

func (p *cloudflareProvisioner) SweepOrphanDNS(ctx context.Context, liveHostnames []string) error {
	managed, err := cloudflarecontroller.ManagedHostnames(ctx, p.logger, p.cfClient)
	if err != nil {
		return err
	}

	orphans := orphanHostnames(managed, liveHostnames)
	if len(orphans) == 0 {
		return nil
	}
	p.logger.Info("sweeping orphaned DNS records", "hostnames", orphans)
	return cloudflarecontroller.DeleteManagedRecords(ctx, p.logger, p.cfClient, orphans)
}

// client builds the tunnel-scoped client every tunnel operation needs.
func (p *cloudflareProvisioner) client(tunnel TunnelRef) *cloudflarecontroller.TunnelClient {
	return cloudflarecontroller.NewTunnelClient(p.logger, p.cfClient, p.accountID, tunnel.ID, tunnel.Name, p.dnsCommentTemplate)
}

func exposuresFor(hostnames []string) []exposure.Exposure {
	exposures := make([]exposure.Exposure, 0, len(hostnames))
	for _, hostname := range hostnames {
		exposures = append(exposures, exposure.Exposure{Hostname: hostname})
	}
	return exposures
}

// orphanHostnames returns the managed hostnames that no live object claims,
// sorted so the sweep is deterministic.
func orphanHostnames(managed map[string]string, live []string) []string {
	liveSet := make(map[string]bool, len(live))
	for _, hostname := range live {
		liveSet[hostname] = true
	}

	var orphans []string
	for hostname, tunnelName := range managed {
		// A record whose tunnel name does not carry this installation's tag was
		// written by another installation on the same account, so it is not ours
		// to delete even when this cluster serves no such hostname.
		if !strings.HasPrefix(tunnelName, TunnelNamePrefix()) {
			continue
		}
		if !liveSet[hostname] {
			orphans = append(orphans, hostname)
		}
	}
	sort.Strings(orphans)
	return orphans
}
