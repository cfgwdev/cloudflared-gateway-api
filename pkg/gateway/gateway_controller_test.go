package gateway

import (
	"context"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// notFoundOnUpdate reproduces the race seen on a live cluster: the reconciler's
// copy of a terminating Gateway is still in the informer cache, but the API
// server has already removed the object, so the update that releases the
// finalizer fails with NotFound.
type notFoundOnUpdate struct {
	client.Client
	resource schema.GroupResource
	failed   bool
}

func (c *notFoundOnUpdate) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if !c.failed {
		c.failed = true
		return apierrors.NewNotFound(c.resource, obj.GetName())
	}
	return c.Client.Update(ctx, obj, opts...)
}

// A Gateway that is already gone is a finished teardown, not a failure: the
// finalizer is released either way, and reporting NotFound makes every
// successful deletion log a reconciler error that reads like a failed teardown.
func TestReleasedGatewayDoesNotSurfaceNotFound(t *testing.T) {
	deleted := metav1.Now()
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "edge",
			Finalizers:        []string{Finalizer},
			DeletionTimestamp: &deleted,
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "cfgw",
			Listeners: []gatewayv1.Listener{{
				Name:     "http",
				Protocol: gatewayv1.HTTPProtocolType,
				Port:     80,
			}},
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, gatewayv1.Install(scheme))
	require.NoError(t, cfgwv1.AddToScheme(scheme))

	racing := &notFoundOnUpdate{
		Client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw).Build(),
		resource: schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "gateways"},
	}
	reconciler := &GatewayReconciler{Client: racing, Provisioner: NoopProvisioner{}}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name},
	})

	require.NoError(t, err)
	require.True(t, racing.failed, "the release update must have been the one that hit NotFound")
}
