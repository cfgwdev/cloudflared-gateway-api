package gateway

import (
	"context"
	"sort"
	"strings"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	cloudflarecontroller "github.com/cfgwdev/cloudflared-gateway-api/pkg/cloudflare-controller"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/exposure"
	"github.com/cloudflare/cloudflare-go"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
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
	// EnsureAccessApp creates or updates the self-hosted Access application of
	// hostname and replaces its policies with the ones spec describes.
	EnsureAccessApp(ctx context.Context, hostname string, spec cfgwv1.AccessPolicySpec) error
	// DeleteAccessApp removes the Access application of hostname when this
	// installation owns it.
	DeleteAccessApp(ctx context.Context, hostname string) error
	// SweepOrphanAccessApps removes the Access applications this installation
	// owns whose hostname is not in liveHostnames.
	SweepOrphanAccessApps(ctx context.Context, liveHostnames []string) error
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

func (NoopProvisioner) EnsureAccessApp(context.Context, string, cfgwv1.AccessPolicySpec) error {
	return nil
}

func (NoopProvisioner) DeleteAccessApp(context.Context, string) error { return nil }

func (NoopProvisioner) SweepOrphanAccessApps(context.Context, []string) error { return nil }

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

// ensureAccessTags creates the ownership tags an Access application references,
// because Cloudflare rejects an application whose tags were never created in the
// account (API error 12130). No unit test can observe this: tests never reach the
// network, so only a live run proves the tags exist before the application does.
func (p *cloudflareProvisioner) ensureAccessTags(ctx context.Context) error {
	present, err := p.accessTagNames(ctx)
	if err != nil {
		return err
	}

	for _, name := range AccessOwnershipTags() {
		if present[name] {
			continue
		}
		if _, err := p.cfClient.CreateAccessTag(ctx, cloudflare.AccountIdentifier(p.accountID), cloudflare.CreateAccessTagParams{Name: name}); err != nil {
			// Two replicas can list together and both create, and Cloudflare
			// rejects the loser as already existing. The tag exists either way,
			// so only a create that leaves it missing is a real failure.
			if names, checkErr := p.accessTagNames(ctx); checkErr == nil && names[name] {
				continue
			}
			return errors.Wrapf(err, "create access tag %s", name)
		}
		p.logger.Info("created access tag", "tag", name)
	}
	return nil
}

func (p *cloudflareProvisioner) accessTagNames(ctx context.Context) (map[string]bool, error) {
	tags, err := p.cfClient.ListAccessTags(ctx, cloudflare.AccountIdentifier(p.accountID), cloudflare.ListAccessTagsParams{})
	if err != nil {
		return nil, errors.Wrap(err, "list access tags")
	}
	names := make(map[string]bool, len(tags))
	for _, tag := range tags {
		names[tag.Name] = true
	}
	return names, nil
}

// ForeignAccessApplicationError reports that an Access application for the
// hostname already exists and was created by another installation, or by another
// tool on the same account. Taking it over would change traffic this controller
// does not own, so the provisioner refuses and the reconciler reports it.
type ForeignAccessApplicationError struct {
	Hostname string
}

func (e *ForeignAccessApplicationError) Error() string {
	return "access application for " + e.Hostname + " exists and is not owned by this installation"
}

// updateAccessApp replays a create payload as an update of application id. The
// two Cloudflare structs carry the same fields, and copying a chosen subset is
// what used to revert every application-level knob — allowed IdPs, cookie
// attributes, CORS, deny page — to its Cloudflare default on the second
// reconcile. The mapping is field for field, including the fields no caller sets
// today: TestAccessAppUpdateReplaysEveryCreateField fills every field of the
// create type with a distinct sentinel and compares the two payloads, so a field
// the mapping omits fails that test rather than reaching Cloudflare unwritten.
//
// Policies are deliberately nil. On the update struct they are a *[]string
// meaning "leave the existing policies alone", and replaceAccessPolicies owns
// policy lifecycle immediately after this call.
func updateAccessApp(id string, params cloudflare.CreateAccessApplicationParams) cloudflare.UpdateAccessApplicationParams {
	return cloudflare.UpdateAccessApplicationParams{
		ID:                             id,
		AllowedIdps:                    params.AllowedIdps,
		AppLauncherVisible:             params.AppLauncherVisible,
		AUD:                            params.AUD,
		AutoRedirectToIdentity:         params.AutoRedirectToIdentity,
		CorsHeaders:                    params.CorsHeaders,
		CustomDenyMessage:              params.CustomDenyMessage,
		CustomDenyURL:                  params.CustomDenyURL,
		CustomNonIdentityDenyURL:       params.CustomNonIdentityDenyURL,
		Domain:                         params.Domain,
		DomainType:                     params.DomainType,
		EnableBindingCookie:            params.EnableBindingCookie,
		GatewayRules:                   params.GatewayRules,
		HttpOnlyCookieAttribute:        params.HttpOnlyCookieAttribute,
		LogoURL:                        params.LogoURL,
		Name:                           params.Name,
		PathCookieAttribute:            params.PathCookieAttribute,
		PrivateAddress:                 params.PrivateAddress,
		SaasApplication:                params.SaasApplication,
		SameSiteCookieAttribute:        params.SameSiteCookieAttribute,
		Destinations:                   params.Destinations,
		ServiceAuth401Redirect:         params.ServiceAuth401Redirect,
		SessionDuration:                params.SessionDuration,
		SkipInterstitial:               params.SkipInterstitial,
		OptionsPreflightBypass:         params.OptionsPreflightBypass,
		Type:                           params.Type,
		AllowAuthenticateViaWarp:       params.AllowAuthenticateViaWarp,
		CustomPages:                    params.CustomPages,
		Tags:                           params.Tags,
		SCIMConfig:                     params.SCIMConfig,
		TargetContexts:                 params.TargetContexts,
		AccessAppLauncherCustomization: params.AccessAppLauncherCustomization,
	}
}

func (p *cloudflareProvisioner) EnsureAccessApp(ctx context.Context, hostname string, spec cfgwv1.AccessPolicySpec) error {
	// The policies are shaped before anything is written. A raw term that does
	// not parse must fail the reconcile without touching Cloudflare; creating or
	// updating the application first would apply half a spec and could leave the
	// hostname holding policies nobody wrote.
	policies, err := buildAccessPolicies(spec)
	if err != nil {
		return errors.Wrapf(err, "build access policies for %s", hostname)
	}

	if err := p.ensureAccessTags(ctx); err != nil {
		return err
	}

	existing, err := p.findAccessApp(ctx, hostname)
	if err != nil {
		return err
	}
	// Another installation or another tool already protects this hostname.
	// Taking the application over would change someone else's traffic.
	if existing != nil && !ownedByThisInstall(existing.Tags) {
		return &ForeignAccessApplicationError{Hostname: hostname}
	}

	params := buildAccessApp(hostname, spec)
	applicationID := ""
	if existing == nil {
		created, err := p.cfClient.CreateAccessApplication(ctx, cloudflare.AccountIdentifier(p.accountID), params)
		if err != nil {
			return errors.Wrapf(err, "create access application %s", hostname)
		}
		applicationID = created.ID
		p.logger.Info("created access application", "hostname", hostname, "application-id", applicationID)
	} else {
		applicationID = existing.ID
		if _, err := p.cfClient.UpdateAccessApplication(ctx, cloudflare.AccountIdentifier(p.accountID), updateAccessApp(existing.ID, params)); err != nil {
			return errors.Wrapf(err, "update access application %s", hostname)
		}
	}

	return p.replaceAccessPolicies(ctx, applicationID, policies)
}

func (p *cloudflareProvisioner) DeleteAccessApp(ctx context.Context, hostname string) error {
	app, err := p.findAccessApp(ctx, hostname)
	if err != nil {
		return err
	}
	// An application this installation does not own may belong to another
	// cluster on the same account, which would legitimately use the hostname.
	if app == nil || !ownedByThisInstall(app.Tags) {
		return nil
	}

	if err := p.cfClient.DeleteAccessApplication(ctx, cloudflare.AccountIdentifier(p.accountID), app.ID); err != nil {
		return errors.Wrapf(err, "delete access application %s", hostname)
	}
	p.logger.Info("deleted access application", "hostname", hostname, "application-id", app.ID)
	return nil
}

func (p *cloudflareProvisioner) SweepOrphanAccessApps(ctx context.Context, liveHostnames []string) error {
	apps, err := p.listAccessApps(ctx)
	if err != nil {
		return err
	}

	refs := make([]accessAppRef, 0, len(apps))
	domains := make(map[string]string, len(apps))
	for _, app := range apps {
		refs = append(refs, accessAppRef{ID: app.ID, Domain: app.Domain, Tags: app.Tags})
		domains[app.ID] = app.Domain
	}

	for _, applicationID := range orphanAccessApps(refs, liveHostnames) {
		if err := p.cfClient.DeleteAccessApplication(ctx, cloudflare.AccountIdentifier(p.accountID), applicationID); err != nil {
			return errors.Wrapf(err, "delete orphaned access application %s", applicationID)
		}
		p.logger.Info("deleted orphaned access application", "hostname", domains[applicationID], "application-id", applicationID)
	}
	return nil
}

// accessAppPageSize is how many Access applications one list page returns. The
// account is shared, so the sweep pages through every application.
const accessAppPageSize = 50

// listAccessApps returns every Access application in the account. The list
// endpoint takes no domain filter, so callers match client-side.
func (p *cloudflareProvisioner) listAccessApps(ctx context.Context) ([]cloudflare.AccessApplication, error) {
	rc := cloudflare.AccountIdentifier(p.accountID)

	var apps []cloudflare.AccessApplication
	for page := 1; ; page++ {
		batch, info, err := p.cfClient.ListAccessApplications(ctx, rc, cloudflare.ListAccessApplicationsParams{
			ResultInfo: cloudflare.ResultInfo{Page: page, PerPage: accessAppPageSize},
		})
		if err != nil {
			return nil, errors.Wrap(err, "list access applications")
		}
		apps = append(apps, batch...)
		if len(batch) == 0 || len(apps) >= info.Total {
			return apps, nil
		}
	}
}

// findAccessApp returns the application whose domain is hostname, or nil.
func (p *cloudflareProvisioner) findAccessApp(ctx context.Context, hostname string) (*cloudflare.AccessApplication, error) {
	apps, err := p.listAccessApps(ctx)
	if err != nil {
		return nil, err
	}
	for i := range apps {
		if apps[i].Domain == hostname {
			return &apps[i], nil
		}
	}
	return nil, nil
}

// replaceAccessPolicies deletes the application's policies before creating the
// new ones. An application with no policy admits no one, so an interruption
// leaves the hostname closed rather than open. Policies are not diffed: the
// spec is the whole truth. A reusable policy is shared with other applications
// and is left attached instead of being deleted.
func (p *cloudflareProvisioner) replaceAccessPolicies(ctx context.Context, applicationID string, policies []cloudflare.CreateAccessPolicyParams) error {
	rc := cloudflare.AccountIdentifier(p.accountID)

	current, _, err := p.cfClient.ListAccessPolicies(ctx, rc, cloudflare.ListAccessPoliciesParams{ApplicationID: applicationID})
	if err != nil {
		return errors.Wrapf(err, "list access policies of %s", applicationID)
	}
	for _, policy := range current {
		if policy.Reusable != nil && *policy.Reusable {
			continue
		}
		if err := p.cfClient.DeleteAccessPolicy(ctx, rc, cloudflare.DeleteAccessPolicyParams{
			ApplicationID: applicationID,
			PolicyID:      policy.ID,
		}); err != nil {
			return errors.Wrapf(err, "delete access policy %s", policy.ID)
		}
	}

	for _, params := range policies {
		params.ApplicationID = applicationID
		if _, err := p.cfClient.CreateAccessPolicy(ctx, rc, params); err != nil {
			return errors.Wrapf(err, "create access policy %q", params.Name)
		}
	}
	return nil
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
