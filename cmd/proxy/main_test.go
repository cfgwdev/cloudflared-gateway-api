package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/dataplane"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Readiness must follow the informer, not the rule count: a Gateway with an
// address but no routes is a working proxy with nothing to serve, and reporting
// it unready would keep it out of its own Service endpoints forever.
func TestAdminHandlerReadiness(t *testing.T) {
	store := dataplane.NewStore()
	handler := adminHandler(store, slog.Default())

	cases := []struct {
		name   string
		swap   *cfgwv1.RouteTableSpec
		status int
	}{
		{name: "before the informer publishes", swap: nil, status: http.StatusServiceUnavailable},
		{name: "applied with no rules", swap: &cfgwv1.RouteTableSpec{}, status: http.StatusOK},
		{name: "applied with rules", swap: &cfgwv1.RouteTableSpec{Rules: []cfgwv1.CompiledRule{
			{Hostnames: []string{"a.example.com"}},
		}}, status: http.StatusOK},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			require.NoError(t, store.Swap(testCase.swap))

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))

			assert.Equal(t, testCase.status, recorder.Code)
		})
	}

	require.NoError(t, store.Swap(nil))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, recorder.Code,
		"a deleted route table must take the proxy out of rotation")
}

func TestAdminHandlerHealthAndMetrics(t *testing.T) {
	handler := adminHandler(dataplane.NewStore(), slog.Default())

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, health.Code, "liveness must not depend on the table being loaded")

	metrics := httptest.NewRecorder()
	handler.ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Equal(t, http.StatusOK, metrics.Code)
}

// The informer handlers must publish only the table this proxy was pointed at, and
// must clear the store when it disappears.
func TestEventHandlerPublishesOnlyItsOwnTable(t *testing.T) {
	var published []string
	deleted := 0
	handler := newEventHandler(
		func(obj client.Object) { published = append(published, obj.GetName()) },
		func() { deleted++ },
	)

	table := &cfgwv1.RouteTable{ObjectMeta: metav1.ObjectMeta{Name: "cfgw-routes-a", Namespace: "default"}}
	handler.OnAdd(table, false)
	handler.OnUpdate(table, table)
	handler.OnDelete(table)

	assert.Equal(t, []string{"cfgw-routes-a", "cfgw-routes-a"}, published)
	assert.Equal(t, 1, deleted)
}
