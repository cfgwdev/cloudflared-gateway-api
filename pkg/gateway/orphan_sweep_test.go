package gateway_test

import (
	"testing"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/sets"
)

// Only tunnels this controller names are candidates, and only when no live
// Gateway claims them. Anything else in the account belongs to someone else.
func TestOrphanTunnelsSelectsOnlyUnowned(t *testing.T) {
	live := sets.New("cfgw-gw-ns-a")
	existing := []string{"cfgw-gw-ns-a", "cfgw-gw-ns-gone", "unrelated-tunnel"}

	assert.Equal(t, []string{"cfgw-gw-ns-gone"}, gateway.OrphanTunnels(live, existing))
}

func TestOrphanTunnelsIsDeterministic(t *testing.T) {
	existing := []string{"cfgw-gw-z", "cfgw-gw-a", "cfgw-gw-m"}

	assert.Equal(t, []string{"cfgw-gw-a", "cfgw-gw-m", "cfgw-gw-z"}, gateway.OrphanTunnels(sets.New[string](), existing))
}

func TestOrphanTunnelsNeverTouchesForeignNames(t *testing.T) {
	existing := []string{"strrl-tunnel", "cfgw-proxy-edge", "cfgw-cloudflared-edge", ""}
	assert.Empty(t, gateway.OrphanTunnels(sets.New[string](), existing),
		"only cfd_tunnel names with the per-Gateway prefix may be deleted")
}
