package gateway

import (
	"context"
	"sort"
	"strings"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// orphanSweepInterval is how often the controller looks for left-over remote
// state. It is a safety net, not the normal teardown path.
const orphanSweepInterval = 10 * time.Minute

// OrphanSweeper deletes Cloudflare state whose owning Gateway no longer exists.
// A finalizer removes the remote state a deleted Gateway caused, but a crash
// between "Gateway gone" and "finalizer ran" would otherwise leak a tunnel and
// its DNS records forever. Registering it as a manager runnable with
// NeedLeaderElection keeps a single replica sweeping.
type OrphanSweeper struct {
	client.Client
	Provisioner CloudflareProvisioner
	Interval    time.Duration
}

// NeedLeaderElection keeps the sweep on the leader, so replicas do not race.
func (s *OrphanSweeper) NeedLeaderElection() bool { return true }

// Start runs the sweep until the manager's context is cancelled.
func (s *OrphanSweeper) Start(ctx context.Context) error {
	interval := s.Interval
	if interval <= 0 {
		interval = orphanSweepInterval
	}

	logger := ctrl.LoggerFrom(ctx).WithName("orphan-sweep")
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.Sweep(ctx); err != nil {
				// A sweep is best effort: a Cloudflare or API hiccup must not take
				// the manager down, and the next tick tries again.
				logger.Error(err, "orphan sweep failed")
			}
		}
	}
}

// Sweep runs one pass: it deletes the tunnels and DNS records no live Gateway
// claims. Individual failures are logged and skipped so one bad object cannot
// block the rest.
func (s *OrphanSweeper) Sweep(ctx context.Context) error {
	logger := ctrl.LoggerFrom(ctx).WithName("orphan-sweep")

	liveTunnels, liveHostnames, err := s.live(ctx)
	if err != nil {
		return err
	}

	liveAccessHostnames, err := s.liveAccessHostnames(ctx)
	if err != nil {
		return err
	}

	tunnels, err := s.Provisioner.ListTunnels(ctx)
	if err != nil {
		return errors.Wrap(err, "list tunnels")
	}
	existing := make([]string, 0, len(tunnels))
	for _, tunnel := range tunnels {
		existing = append(existing, tunnel.Name)
	}

	for _, name := range OrphanTunnels(liveTunnels, existing) {
		if err := s.Provisioner.DeleteTunnel(ctx, name); err != nil {
			logger.Error(err, "unable to delete orphaned tunnel", "tunnel-name", name)
			continue
		}
		logger.Info("deleted orphaned tunnel", "tunnel-name", name)
	}

	if err := s.Provisioner.SweepOrphanDNS(ctx, sets.List(liveHostnames)); err != nil {
		return errors.Wrap(err, "sweep orphaned DNS records")
	}
	if err := s.Provisioner.SweepOrphanAccessApps(ctx, sets.List(liveAccessHostnames)); err != nil {
		return errors.Wrap(err, "sweep orphaned Access applications")
	}
	return nil
}

// liveAccessHostnames returns every hostname a live AccessPolicy may still
// protect. The set is exactly the one teardown clears, taken from
// accessPolicyHostnames — declared hostnames plus the hostnames the targets
// serve through a listener this controller serves, with no route-status gate, so
// a status write that has not landed yet cannot make a live protection look
// orphaned and open an unauthenticated window. A hostname nothing serves only
// keeps a harmless application alive.
//
// Only terminating policies are excluded. A policy failing HasRule is kept: an
// invalid edit leaves the last-known-good application in place, so sweeping its
// hostnames would delete the protection the reconciler deliberately kept. It
// still provisions nothing and still loses its claim, so a valid policy on the
// same hostname takes the application over.
func (s *OrphanSweeper) liveAccessHostnames(ctx context.Context) (sets.Set[string], error) {
	policies := &cfgwv1.AccessPolicyList{}
	if err := s.List(ctx, policies); err != nil {
		return nil, errors.Wrap(err, "list AccessPolicies")
	}

	hostnames := sets.New[string]()
	for i := range policies.Items {
		policy := &policies.Items[i]
		if !policy.DeletionTimestamp.IsZero() {
			continue
		}
		candidates, err := accessPolicyHostnames(ctx, s.Client, policy)
		if err != nil {
			return nil, err
		}
		hostnames.Insert(sets.List(candidates)...)
	}
	return hostnames, nil
}

// live returns the tunnel names and DNS hostnames of every Gateway this
// controller owns. Ownership is proven by the finalizer, not by the
// GatewayClass: a terminating Gateway still exists, and a Gateway whose class
// was deleted first is still ours to clean up. The class only widens the set to
// Gateways that are about to be claimed.
func (s *OrphanSweeper) live(ctx context.Context) (sets.Set[string], sets.Set[string], error) {
	claimedClasses, baseDomains, err := s.ourClasses(ctx)
	if err != nil {
		return nil, nil, err
	}

	gateways := &gatewayv1.GatewayList{}
	if err := s.List(ctx, gateways); err != nil {
		return nil, nil, errors.Wrap(err, "list Gateways")
	}

	tunnels := sets.New[string]()
	hostnames := sets.New[string]()
	for i := range gateways.Items {
		gw := &gateways.Items[i]
		className := string(gw.Spec.GatewayClassName)
		if !claimedClasses.Has(className) && !controllerutil.ContainsFinalizer(gw, Finalizer) {
			continue
		}
		tunnels.Insert(TunnelName(gw))

		// Hostnames are recomputed from the spec and the attached routes, not
		// only from the status: a record whose status write has not landed yet is
		// still ours to keep, and a route hostname is only published by the
		// Gateway reconciler.
		hostnames.Insert(GatewayHostnames(gw)...)
		served, err := ServedHostnames(ctx, s.Client, gw, baseDomains[className])
		if err != nil {
			return nil, nil, err
		}
		hostnames.Insert(served...)
	}
	return tunnels, hostnames, nil
}

// ourClasses returns the names of the GatewayClasses this controller serves and
// the base domain each one resolves to, so live hostnames can be derived without
// a status address.
func (s *OrphanSweeper) ourClasses(ctx context.Context) (sets.Set[string], map[string]string, error) {
	classes := &gatewayv1.GatewayClassList{}
	if err := s.List(ctx, classes); err != nil {
		return nil, nil, errors.Wrap(err, "list GatewayClasses")
	}

	ours := sets.New[string]()
	baseDomains := map[string]string{}
	for i := range classes.Items {
		gc := &classes.Items[i]
		if gc.Spec.ControllerName != ControllerName {
			continue
		}
		ours.Insert(gc.Name)
		baseDomain, err := baseDomainOf(ctx, s.Client, gc)
		if err != nil {
			return nil, nil, err
		}
		baseDomains[gc.Name] = baseDomain
	}
	return ours, baseDomains, nil
}

// OrphanTunnels returns the tunnel names in existing that no live Gateway
// claims. Only names with the per-Gateway prefix are candidates: everything else
// in the account was created by someone else and is never touched.
func OrphanTunnels(live sets.Set[string], existing []string) []string {
	var orphans []string
	for _, name := range existing {
		if !strings.HasPrefix(name, TunnelNamePrefix()) {
			continue
		}
		if live.Has(name) {
			continue
		}
		orphans = append(orphans, name)
	}
	sort.Strings(orphans)
	return orphans
}
