package gateway_test

import (
	"context"
	"strings"
	"testing"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
)

// Only tunnels this controller names are candidates, and only when no live
// Gateway claims them. Anything else in the account belongs to someone else.
func TestOrphanTunnelsSelectsOnlyUnowned(t *testing.T) {
	live := sets.New(tunnelName("ns", "a"))
	gone := tunnelName("ns", "gone")
	existing := []string{tunnelName("ns", "a"), gone, "unrelated-tunnel"}

	assert.Equal(t, []string{gone}, gateway.OrphanTunnels(live, existing))
}

func TestOrphanTunnelsIsDeterministic(t *testing.T) {
	existing := []string{tunnelName("ns", "z"), tunnelName("ns", "a"), tunnelName("ns", "m")}

	assert.Equal(t, []string{tunnelName("ns", "a"), tunnelName("ns", "m"), tunnelName("ns", "z")},
		gateway.OrphanTunnels(sets.New[string](), existing))
}

func TestOrphanTunnelsNeverTouchesForeignNames(t *testing.T) {
	existing := []string{"legacy-tunnel", "cfgw-proxy-edge", "cfgw-cloudflared-edge", ""}
	assert.Empty(t, gateway.OrphanTunnels(sets.New[string](), existing),
		"only cfd_tunnel names with the per-Gateway prefix may be deleted")
}

// Every installation names its tunnels with its own tag. A tunnel that carries
// another installation's tag belongs to another cluster sharing the Cloudflare
// account, and must never be treated as an orphan.
func TestOrphanSweepsLeaveOtherInstallationsAlone(t *testing.T) {
	own := gateway.TunnelName(&gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "edge"}})
	other := strings.Replace(own, gateway.TunnelNamePrefix(), "cfgw-gw-abcdef-", 1)

	assert.Empty(t, gateway.OrphanTunnels(sets.New[string](), []string{other}))
	assert.Equal(t, []string{own}, gateway.OrphanTunnels(sets.New[string](), []string{own}))
}

// tunnelName is the name this installation gives the tunnel of a Gateway.
func tunnelName(namespace string, name string) string {
	return gateway.TunnelName(&gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
}

// accessSweepRecorder records the live hostname set the sweeper hands to the
// Access orphan sweep. It embeds NoopProvisioner so every other provisioner call
// is a no-op and the test only observes the Access sweep.
type accessSweepRecorder struct {
	gateway.NoopProvisioner

	Calls [][]string
	Err   error
}

func (p *accessSweepRecorder) SweepOrphanAccessApps(_ context.Context, liveHostnames []string) error {
	if p.Err != nil {
		return p.Err
	}
	p.Calls = append(p.Calls, append([]string(nil), liveHostnames...))
	return nil
}

func sweepScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, gatewayv1.Install(scheme))
	require.NoError(t, cfgwv1.AddToScheme(scheme))
	return scheme
}

func sweepAccessPolicy(namespace, name string, refs []string, rules []cfgwv1.AccessRule, mutate ...func(*cfgwv1.AccessPolicy)) *cfgwv1.AccessPolicy {
	policy := &cfgwv1.AccessPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       cfgwv1.AccessPolicySpec{Rules: rules},
	}
	for _, ref := range refs {
		policy.Spec.TargetRefs = append(policy.Spec.TargetRefs, gatewayv1alpha2.LocalPolicyTargetReference{
			Group: gatewayv1alpha2.Group(gatewayv1.GroupVersion.Group),
			Kind:  "HTTPRoute",
			Name:  gatewayv1alpha2.ObjectName(ref),
		})
	}
	for _, apply := range mutate {
		apply(policy)
	}
	return policy
}

func sweepRoute(namespace, name string, hostnames ...string) *gatewayv1.HTTPRoute {
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	for _, hostname := range hostnames {
		route.Spec.Hostnames = append(route.Spec.Hostnames, gatewayv1.Hostname(hostname))
	}
	return route
}

func sweepAccessRules() []cfgwv1.AccessRule {
	return []cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow, EmailDomains: []string{"example.com"}}}
}

func sweepEmptyRules() []cfgwv1.AccessRule {
	return []cfgwv1.AccessRule{{Decision: cfgwv1.AccessDecisionAllow}}
}

// A live AccessPolicy protects every hostname its target route declares or serves,
// and only those. A terminating policy is tearing its own protection down, so it
// may not keep an app alive. A policy failing HasRule is kept: an invalid edit
// leaves the last-known-good app in place, so sweeping it would delete the
// protection the reconciler deliberately kept. The set is taken without the route
// status, so a missing status write can never delete a live protection.
func TestSweepPassesLiveAccessHostnames(t *testing.T) {
	valid := sweepAccessPolicy("apps", "protect", []string{"web"}, sweepAccessRules())
	terminating := sweepAccessPolicy("apps", "leaving", []string{"terminated"}, sweepAccessRules(),
		func(policy *cfgwv1.AccessPolicy) {
			policy.Finalizers = []string{"cfgw.dev/test"}
			policy.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		})
	invalid := sweepAccessPolicy("apps", "empty", []string{"unprotected"}, sweepEmptyRules())

	provisioner := &accessSweepRecorder{}
	sweeper := &gateway.OrphanSweeper{
		Client: fake.NewClientBuilder().WithScheme(sweepScheme(t)).WithObjects(
			valid, terminating, invalid,
			sweepRoute("apps", "web", "a.example.com", "b.example.com"),
			sweepRoute("apps", "terminated", "terminating.example.com"),
			sweepRoute("apps", "unprotected", "invalid.example.com"),
		).Build(),
		Provisioner: provisioner,
	}

	require.NoError(t, sweeper.Sweep(context.Background()))
	require.Len(t, provisioner.Calls, 1, "the sweep calls the Access sweep exactly once")
	assert.Equal(t, []string{"a.example.com", "b.example.com", "invalid.example.com"}, provisioner.Calls[0],
		"a terminating policy holds nothing; an invalid one holds the app it kept")
}

// The live set is a sorted set, not a list built in list order: two sweeps over
// the same objects added in opposite order must hand the provisioner the same
// slice.
func TestSweepAccessHostnamesAreSortedRegardlessOfObjectOrder(t *testing.T) {
	objects := func() []client.Object {
		return []client.Object{
			sweepAccessPolicy("apps", "z", []string{"zroute"}, sweepAccessRules()),
			sweepAccessPolicy("apps", "a", []string{"aroute", "broute"}, sweepAccessRules()),
			sweepRoute("apps", "zroute", "z.example.com"),
			sweepRoute("apps", "aroute", "b.example.com"),
			sweepRoute("apps", "broute", "a.example.com"),
		}
	}

	want := []string{"a.example.com", "b.example.com", "z.example.com"}
	for name, order := range map[string]func([]client.Object) []client.Object{
		"forward":  func(objs []client.Object) []client.Object { return objs },
		"reversed": reverseObjects,
	} {
		t.Run(name, func(t *testing.T) {
			provisioner := &accessSweepRecorder{}
			sweeper := &gateway.OrphanSweeper{
				Client:      fake.NewClientBuilder().WithScheme(sweepScheme(t)).WithObjects(order(objects())...).Build(),
				Provisioner: provisioner,
			}

			require.NoError(t, sweeper.Sweep(context.Background()))
			require.Len(t, provisioner.Calls, 1)
			assert.Equal(t, want, provisioner.Calls[0])
		})
	}
}

func reverseObjects(objs []client.Object) []client.Object {
	reversed := make([]client.Object, 0, len(objs))
	for i := len(objs) - 1; i >= 0; i-- {
		reversed = append(reversed, objs[i])
	}
	return reversed
}

// A failed Access sweep must fail the pass, like the DNS sweep does: swallowing
// it would leave an orphan app alive until the next tick and hide the error.
func TestSweepFailsWhenTheAccessSweepFails(t *testing.T) {
	provisioner := &accessSweepRecorder{Err: errors.New("cloudflare unavailable")}
	sweeper := &gateway.OrphanSweeper{
		Client:      fake.NewClientBuilder().WithScheme(sweepScheme(t)).Build(),
		Provisioner: provisioner,
	}

	err := sweeper.Sweep(context.Background())
	require.Error(t, err)
	assert.ErrorContains(t, err, "sweep orphaned Access applications")
	assert.ErrorContains(t, err, "cloudflare unavailable")
}
