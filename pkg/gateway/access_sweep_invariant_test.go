package gateway

import (
	"context"
	"testing"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// accessScenario is one reconciler fixture whose provisioned hostnames are
// compared against the live set the orphan sweep computes from the same objects.
type accessScenario struct {
	name string
	// objects are the cluster objects the reconciler and the sweeper both read.
	objects []client.Object
	// policies are reconciled before the comparison, in the order given.
	policies []*cfgwv1.AccessPolicy
	// wantEnsured pins what the reconciler provisions, so a scenario that stops
	// provisioning cannot pass the subset property vacuously.
	wantEnsured []string
}

// singletonScenario is the common fixture: one Gateway, one route and one policy
// already claimed, reconciling to the hostnames served through the listener.
func singletonScenario(name string, listenerHostname *string, routeHostnames []string, want []string) accessScenario {
	var hostname *gatewayv1.Hostname
	if listenerHostname != nil {
		hostname = ptr.To(gatewayv1.Hostname(*listenerHostname))
	}
	gw := servingGateway("apps", "edge", hostname)
	route := attachedRoute("apps", "web", routeHostnames, gw)
	policy := claimedPolicy(accessPolicy("apps", "protect", []string{"web"}, allowRule()))
	return accessScenario{
		name:        name,
		objects:     []client.Object{gw, route, policy},
		policies:    []*cfgwv1.AccessPolicy{policy},
		wantEnsured: want,
	}
}

// accessScenarios covers every way a route's served hostnames differ from the
// hostnames its spec declares. Two of them are the shapes that made the sweep
// delete a live application: the reconciler provisions the intersection with the
// listener, which is not a subset of the declared hostnames.
func accessScenarios() []accessScenario {
	exact := "app.example.com"
	wildcard := "*.example.com"

	conflictGateway := servingGateway("apps", "edge", nil)
	sharedRoute := attachedRoute("apps", "web", []string{exact}, conflictGateway)
	ownRoute := attachedRoute("apps", "api", []string{"api.example.com"}, conflictGateway)
	older := claimedPolicy(accessPolicy("apps", "older", []string{"web"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Second))
	}))
	newer := claimedPolicy(accessPolicy("apps", "newer", []string{"web", "api"}, allowRule(), func(p *cfgwv1.AccessPolicy) {
		p.CreationTimestamp = metav1.Now()
	}))

	return []accessScenario{
		singletonScenario("route-hostname", &exact, []string{exact}, []string{exact}),
		// A route that declares nothing serves whatever its listener serves.
		singletonScenario("route-declares-nothing-inherits-listener", &exact, nil, []string{exact}),
		// The listener narrows a wildcard route down to the one name it serves.
		singletonScenario("wildcard-route-narrowed-by-listener", &exact, []string{wildcard}, []string{exact}),
		singletonScenario("wildcard-passthrough", &wildcard, []string{wildcard}, []string{wildcard}),
		singletonScenario("listener-serves-every-name", nil, []string{"b.example.com", "a.example.com"},
			[]string{"a.example.com", "b.example.com"}),
		// A wildcard listener narrows an exact route hostname.
		singletonScenario("exact-route-narrowed-by-wildcard-listener", &wildcard, []string{"api.example.com"},
			[]string{"api.example.com"}),
		{
			name:        "conflicted-policy-provisions-only-what-it-owns",
			objects:     []client.Object{conflictGateway, sharedRoute, ownRoute, older, newer},
			policies:    []*cfgwv1.AccessPolicy{older, newer},
			wantEnsured: []string{exact, "api.example.com"},
		},
	}
}

// The orphan sweep runs every ten minutes without a watch, so any hostname the
// reconciler provisions must be in the live set it computes from the same
// objects. Otherwise the sweep deletes a live protection while the policy keeps
// reporting Programmed=True, and no event re-creates it. The comparison is driven
// through Reconcile so a reconciler change that provisions something the sweep
// does not know about fails here.
func TestReconcilerNeverProvisionsAHostnameTheSweepWouldDelete(t *testing.T) {
	for _, scenario := range accessScenarios() {
		t.Run(scenario.name, func(t *testing.T) {
			provisioner := &recordingProvisioner{}
			r := accessReconciler(t, provisioner, scenario.objects...)

			for _, policy := range scenario.policies {
				reconcilePolicy(t, r, policy)
			}

			require.Equal(t, scenario.wantEnsured, provisioner.ensuredHostnames())

			live, err := (&OrphanSweeper{Client: r.Client}).liveAccessHostnames(context.Background())
			require.NoError(t, err)
			require.Subset(t, sets.List(live), provisioner.ensuredHostnames(),
				"the sweep would delete a hostname the reconciler provisioned")
		})
	}
}
