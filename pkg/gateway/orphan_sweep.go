package gateway

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
	return nil
}

// live returns the tunnel names and DNS hostnames of every Gateway this
// controller claims. A Gateway that is terminating still exists, so its state is
// live and the teardown finalizer, not the sweep, is what removes it.
func (s *OrphanSweeper) live(ctx context.Context) (sets.Set[string], sets.Set[string], error) {
	classes := &gatewayv1.GatewayClassList{}
	if err := s.List(ctx, classes); err != nil {
		return nil, nil, errors.Wrap(err, "list GatewayClasses")
	}
	claimedClasses := sets.New[string]()
	for i := range classes.Items {
		if classes.Items[i].Spec.ControllerName == ControllerName {
			claimedClasses.Insert(classes.Items[i].Name)
		}
	}

	gateways := &gatewayv1.GatewayList{}
	if err := s.List(ctx, gateways); err != nil {
		return nil, nil, errors.Wrap(err, "list Gateways")
	}

	tunnels := sets.New[string]()
	hostnames := sets.New[string]()
	for i := range gateways.Items {
		gw := &gateways.Items[i]
		if !claimedClasses.Has(string(gw.Spec.GatewayClassName)) {
			continue
		}
		tunnels.Insert(TunnelName(gw))
		hostnames.Insert(GatewayHostnames(gw)...)
	}
	return tunnels, hostnames, nil
}

// OrphanTunnels returns the tunnel names in existing that no live Gateway
// claims. Only names with the per-Gateway prefix are candidates: everything else
// in the account was created by someone else and is never touched.
func OrphanTunnels(live sets.Set[string], existing []string) []string {
	var orphans []string
	for _, name := range existing {
		if !strings.HasPrefix(name, tunnelNamePrefix) {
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
