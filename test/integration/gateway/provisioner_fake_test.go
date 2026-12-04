package gateway_test

import (
	"context"
	"sync"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
)

// recordingProvisioner records what the reconciler asked Cloudflare to do and
// can be told to fail, so call order, idempotence and failure handling are
// assertable without touching the network.
type recordingProvisioner struct {
	gateway.NoopProvisioner

	mu         sync.Mutex
	ensured    []string
	deleted    []string
	catchAlls  []string
	written    []string
	lastEnsure []string
	removed    []string

	failDeleteTunnel   error
	tunnelIDs          map[string]string
	tunnelList         []gateway.TunnelRef
	sweptHostnames     []string
	cleanedConnections []string
	ensureTunnelCalls  int
}

func newRecordingProvisioner() *recordingProvisioner {
	return &recordingProvisioner{tunnelIDs: map[string]string{}}
}

func (p *recordingProvisioner) ensureCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ensureTunnelCalls
}

func (p *recordingProvisioner) EnsureTunnel(_ context.Context, tunnelName string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.ensured = append(p.ensured, tunnelName)
	p.ensureTunnelCalls++
	if id, ok := p.tunnelIDs[tunnelName]; ok {
		return id, nil
	}
	id := "tunnel-id-" + tunnelName
	p.tunnelIDs[tunnelName] = id
	return id, nil
}

func (p *recordingProvisioner) DeleteTunnel(_ context.Context, tunnelName string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.failDeleteTunnel != nil {
		return p.failDeleteTunnel
	}
	p.deleted = append(p.deleted, tunnelName)
	return nil
}

func (p *recordingProvisioner) TunnelToken(_ context.Context, tunnel gateway.TunnelRef) (string, error) {
	return "token-of-" + tunnel.Name, nil
}

func (p *recordingProvisioner) SetCatchAll(_ context.Context, _ gateway.TunnelRef, proxyTarget string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.catchAlls = append(p.catchAlls, proxyTarget)
	return nil
}

func (p *recordingProvisioner) EnsureDNS(_ context.Context, _ gateway.TunnelRef, hostnames []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.written = append(p.written, hostnames...)
	p.lastEnsure = append([]string(nil), hostnames...)
	return nil
}

func (p *recordingProvisioner) DeleteDNS(_ context.Context, _ gateway.TunnelRef, hostnames []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.removed = append(p.removed, hostnames...)
	return nil
}

func (p *recordingProvisioner) CleanupTunnelConnections(_ context.Context, tunnel gateway.TunnelRef) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.cleanedConnections = append(p.cleanedConnections, tunnel.Name)
	return nil
}

func (p *recordingProvisioner) ListTunnels(context.Context) ([]gateway.TunnelRef, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]gateway.TunnelRef(nil), p.tunnelList...), nil
}

func (p *recordingProvisioner) SweepOrphanDNS(_ context.Context, liveHostnames []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.sweptHostnames = append([]string(nil), liveHostnames...)
	return nil
}

func (p *recordingProvisioner) swept() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sweptHostnames...)
}

// lastWrite is the hostname set of the most recent EnsureDNS call: the DNS state
// the Gateway is currently asking for.
func (p *recordingProvisioner) lastWrite() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.lastEnsure...)
}

func (p *recordingProvisioner) writtenHostnames() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.written...)
}

func (p *recordingProvisioner) removedHostnames() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.removed...)
}

func (p *recordingProvisioner) ensuredTunnels() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.ensured...)
}

func (p *recordingProvisioner) deletedTunnels() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.deleted...)
}

func (p *recordingProvisioner) catchAllTargets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.catchAlls...)
}
