package gateway_test

import (
	"strings"
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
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
	existing := []string{"strrl-tunnel", "cfgw-proxy-edge", "cfgw-cloudflared-edge", ""}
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
