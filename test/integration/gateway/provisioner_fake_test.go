package gateway_test

import (
	"context"
	"fmt"
	"sync"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"k8s.io/apimachinery/pkg/runtime"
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
	failEnsureDNS      error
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

func (p *recordingProvisioner) EnsureDNS(_ context.Context, _ gateway.TunnelRef, hostnames []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.lastEnsure = append([]string(nil), hostnames...)
	if p.failEnsureDNS != nil {
		return p.failEnsureDNS
	}
	p.written = append(p.written, hostnames...)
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

// recordingEvents keeps the events a reconcile emitted, so a problem the status
// cannot express is still assertable.
type recordingEvents struct {
	mu     sync.Mutex
	events []recordedEvent
}

type recordedEvent struct {
	eventType string
	reason    string
	note      string
}

func (e *recordingEvents) Eventf(
	_ runtime.Object, _ runtime.Object, eventType string, reason string, _ string, note string, args ...interface{},
) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.events = append(e.events, recordedEvent{eventType: eventType, reason: reason, note: fmt.Sprintf(note, args...)})
}

func (e *recordingEvents) AnnotatedEventf(
	_ runtime.Object, _ runtime.Object, _ map[string]string, eventType string, reason string, _ string, note string, args ...interface{},
) {
	e.Eventf(nil, nil, eventType, reason, "", note, args...)
}

func (e *recordingEvents) recorded() []recordedEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]recordedEvent(nil), e.events...)
}
