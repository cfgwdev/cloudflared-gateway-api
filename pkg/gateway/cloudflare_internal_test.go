package gateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The account is shared: another installation of this controller on the same
// Cloudflare account owns its own managed records, and its hostnames are not in
// this cluster's live set. Only records written for a tunnel carrying this
// installation's name prefix are candidates.
func TestOrphanHostnamesIgnoresOtherInstallations(t *testing.T) {
	managed := map[string]string{
		TunnelNamePrefix() + "default-gone": "ignored",
		"other.example.com":                 "cfgw-gw-ffffff-default-other",
	}

	assert.Equal(t, []string{"dead.example.com"}, orphanHostnames(map[string]string{
		"dead.example.com":  TunnelNamePrefix() + "default-dead",
		"other.example.com": "cfgw-gw-ffffff-default-other",
	}, nil))

	assert.Empty(t, orphanHostnames(managed, []string{TunnelNamePrefix() + "default-gone"}))
}

// A live hostname is never an orphan, whatever tunnel owns it.
func TestOrphanHostnamesKeepsLiveHostnames(t *testing.T) {
	managed := map[string]string{
		"kept.example.com":  TunnelNamePrefix() + "default-kept",
		"stale.example.com": TunnelNamePrefix() + "default-stale",
	}

	assert.Equal(t, []string{"stale.example.com"}, orphanHostnames(managed, []string{"kept.example.com"}))
}
