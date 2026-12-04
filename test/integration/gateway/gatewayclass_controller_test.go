package gateway_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// controllerGroup is our API group as the Gateway API Group type.
var controllerGroup = gatewayv1.Group(cfgwv1.GroupVersion.Group)

// TestGatewayClassAccepted covers the conformance setup gate: a GatewayClass
// that names our controller is accepted, and the condition records the
// generation it was computed from.
func TestGatewayClassAccepted(t *testing.T) {
	createGatewayClass(t, "test-accepted", gateway.ControllerName, nil)

	reconcileGatewayClass(t, "test-accepted")

	gc := getGatewayClass(t, "test-accepted")
	cond := acceptedCondition(t, gc)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonAccepted), cond.Reason)
	assert.Equal(t, gc.Generation, cond.ObservedGeneration)
}

// TestGatewayClassWrongControllerIgnored covers the rule that a controller must
// never touch a GatewayClass claimed by another implementation.
func TestGatewayClassWrongControllerIgnored(t *testing.T) {
	gc := createGatewayClass(t, "test-foreign", "example.com/other", nil)
	// The Gateway API CRD defaults status to a Pending Accepted condition, so
	// "we wrote nothing" is proven by the resource never being updated rather
	// than by an empty condition list.
	before := gc.DeepCopy()

	reconcileGatewayClass(t, "test-foreign")

	after := getGatewayClass(t, "test-foreign")
	assert.Equal(t, before.ResourceVersion, after.ResourceVersion,
		"reconciler must not write to a GatewayClass owned by another controller")
	assert.Equal(t, before.Status.Conditions, after.Status.Conditions,
		"status conditions of a foreign GatewayClass must be untouched")
	assert.Empty(t, after.Finalizers, "reconciler must not add a finalizer to a foreign GatewayClass")
}

// TestGatewayClassInvalidParams covers the brief's unresolvable parametersRef case.
func TestGatewayClassInvalidParams(t *testing.T) {
	createGatewayClass(t, "test-invalid-params", gateway.ControllerName, &gatewayv1.ParametersReference{
		Group: controllerGroup,
		Kind:  "GatewayClassConfig",
		Name:  "does-not-exist",
	})

	reconcileGatewayClass(t, "test-invalid-params")

	gc := getGatewayClass(t, "test-invalid-params")
	cond := acceptedCondition(t, gc)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "InvalidParameters", cond.Reason)
	assert.Equal(t, gc.Generation, cond.ObservedGeneration)
	assert.NotEmpty(t, cond.Message, "an operator needs to know why the referent was rejected")
}

// TestGatewayClassParametersResolution walks the parametersRef decision table.
func TestGatewayClassParametersResolution(t *testing.T) {
	const configName = "params-valid"

	config := &cfgwv1.GatewayClassConfig{
		ObjectMeta: metav1.ObjectMeta{Name: configName},
		Spec:       cfgwv1.GatewayClassConfigSpec{BaseDomain: "example.com"},
	}
	require.NoError(t, k8sClient.Create(testCtx, config), "create GatewayClassConfig %q", configName)
	requireCleanup(t, config)

	validRef := func() *gatewayv1.ParametersReference {
		return &gatewayv1.ParametersReference{
			Group: controllerGroup,
			Kind:  "GatewayClassConfig",
			Name:  configName,
		}
	}

	tests := []struct {
		name       string
		ref        *gatewayv1.ParametersReference
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "cluster-scoped referent is resolved",
			ref:        validRef(),
			wantStatus: metav1.ConditionTrue,
			wantReason: string(gatewayv1.GatewayClassReasonAccepted),
		},
		{
			name:       "unsupported group",
			ref:        &gatewayv1.ParametersReference{Group: "example.com", Kind: "GatewayClassConfig", Name: configName},
			wantStatus: metav1.ConditionFalse,
			wantReason: string(gatewayv1.GatewayClassReasonInvalidParameters),
		},
		{
			name:       "unsupported kind",
			ref:        &gatewayv1.ParametersReference{Group: controllerGroup, Kind: "ConfigMap", Name: configName},
			wantStatus: metav1.ConditionFalse,
			wantReason: string(gatewayv1.GatewayClassReasonInvalidParameters),
		},
		{
			name: "namespace set on a cluster-scoped referent",
			ref: &gatewayv1.ParametersReference{
				Group:     controllerGroup,
				Kind:      "GatewayClassConfig",
				Name:      configName,
				Namespace: ptr.To(gatewayv1.Namespace("default")),
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: string(gatewayv1.GatewayClassReasonInvalidParameters),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			className := "test-params-" + strings.ReplaceAll(tt.name, " ", "-")
			createGatewayClass(t, className, gateway.ControllerName, tt.ref)

			reconcileGatewayClass(t, className)

			cond := acceptedCondition(t, getGatewayClass(t, className))
			assert.Equal(t, tt.wantStatus, cond.Status)
			assert.Equal(t, tt.wantReason, cond.Reason)
			assert.NotEmpty(t, cond.Message)
		})
	}
}

// TestGatewayClassBaseDomainValidated covers the two layers that keep an
// unusable baseDomain away from the DNS names later plans build from it. The
// CRD schema rejects a missing value outright, and the controller rejects a
// present-but-blank referent: a referent that exists but is malformed is the
// Gateway API's InvalidParameters case, and accepting the class would hand the
// rest of the pipeline an empty DNS zone.
func TestGatewayClassBaseDomainValidated(t *testing.T) {
	// A baseDomain is required, so the API server must refuse an empty one.
	err := k8sClient.Create(testCtx, &cfgwv1.GatewayClassConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "params-empty-domain"},
		Spec:       cfgwv1.GatewayClassConfigSpec{BaseDomain: ""},
	})
	require.Error(t, err, "the CRD must reject an empty baseDomain")
	assert.Contains(t, err.Error(), "baseDomain", "the rejection should name the offending field")

	// Whitespace satisfies the schema's minimum length but is still no DNS
	// zone, which makes it the referent the controller itself has to reject.
	config := &cfgwv1.GatewayClassConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "params-blank-domain"},
		Spec:       cfgwv1.GatewayClassConfigSpec{BaseDomain: "   "},
	}
	require.NoError(t, k8sClient.Create(testCtx, config), "create GatewayClassConfig %q", config.Name)
	requireCleanup(t, config)

	createGatewayClass(t, "test-blank-domain", gateway.ControllerName, &gatewayv1.ParametersReference{
		Group: controllerGroup,
		Kind:  "GatewayClassConfig",
		Name:  config.Name,
	})

	reconcileGatewayClass(t, "test-blank-domain")

	cond := acceptedCondition(t, getGatewayClass(t, "test-blank-domain"))
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonInvalidParameters), cond.Reason)
	assert.Contains(t, cond.Message, "baseDomain", "an operator needs to know which field is unusable")
}

// TestGatewayClassObservedGenerationBump covers the conformance
// GatewayClassObservedGenerationBump requirement: a spec change bumps the
// generation and the next reconcile must observe the new one.
func TestGatewayClassObservedGenerationBump(t *testing.T) {
	createGatewayClass(t, "test-generation", gateway.ControllerName, nil)
	reconcileGatewayClass(t, "test-generation")

	first := getGatewayClass(t, "test-generation")
	require.Equal(t, first.Generation, acceptedCondition(t, first).ObservedGeneration)
	originalGeneration := first.Generation

	first.Spec.Description = ptr.To("updated")
	require.NoError(t, k8sClient.Update(testCtx, first), "update GatewayClass description")

	reconcileGatewayClass(t, "test-generation")

	updated := getGatewayClass(t, "test-generation")
	require.Greater(t, updated.Generation, originalGeneration, "the spec update should bump the generation")
	cond := acceptedCondition(t, updated)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, updated.Generation, cond.ObservedGeneration)
}

// TestGatewayClassThroughManager proves the reconciler is wired to the manager:
// classes claiming our controller name are reconciled, classes claiming another
// controller are never enqueued, and a class rejected for a missing referent
// recovers once the referent is created.
func TestGatewayClassThroughManager(t *testing.T) {
	startTestManager(t, func(mgr manager.Manager) error {
		return (&gateway.GatewayClassReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
	})

	// Create the foreign class first: informer events are delivered in order, so
	// once our class is accepted below, the foreign event has already been seen.
	foreign := createGatewayClass(t, "test-manager-foreign", "example.com/other", nil)
	before := foreign.DeepCopy()

	createGatewayClass(t, "test-manager-accepted", gateway.ControllerName, nil)
	waitForAcceptedCondition(t, "test-manager-accepted", metav1.ConditionTrue, string(gatewayv1.GatewayClassReasonAccepted))

	untouched := getGatewayClass(t, "test-manager-foreign")
	assert.Equal(t, before.ResourceVersion, untouched.ResourceVersion,
		"the manager must not reconcile a GatewayClass owned by another controller")

	createGatewayClass(t, "test-manager-late-config", gateway.ControllerName, &gatewayv1.ParametersReference{
		Group: controllerGroup,
		Kind:  "GatewayClassConfig",
		Name:  "late-config",
	})
	waitForAcceptedCondition(t, "test-manager-late-config", metav1.ConditionFalse, "InvalidParameters")

	config := &cfgwv1.GatewayClassConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "late-config"},
		Spec:       cfgwv1.GatewayClassConfigSpec{BaseDomain: "example.com"},
	}
	require.NoError(t, k8sClient.Create(testCtx, config), "create GatewayClassConfig %q", config.Name)
	requireCleanup(t, config)

	waitForAcceptedCondition(t, "test-manager-late-config", metav1.ConditionTrue, string(gatewayv1.GatewayClassReasonAccepted))
}

// startTestManager runs one manager for the test and registers the reconcilers
// supplied by the caller. Registration goes through the caller so later plans
// can add their own controllers here: controller-runtime's registry rejects a
// second controller with an existing name, and that failure reads as unrelated
// to the test that caused it.
func startTestManager(t *testing.T, setups ...func(manager.Manager) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(testCtx)

	mgr, err := manager.New(restConfig, manager.Options{
		Scheme:                 testScheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		// Controller names are unique per process, not per manager: several tests
		// build a manager with a controller of the same name, which the default
		// validation rejects with an error that reads as unrelated to the test.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	for _, setup := range setups {
		require.NoError(t, setup(mgr), "register reconciler on the test manager")
	}

	managerErr := make(chan error, 1)
	go func() {
		managerErr <- mgr.Start(ctx)
	}()

	// Wait on the cache, the manager's own failure, and a deadline together: an
	// unread manager error used to surface only as a package timeout with no
	// diagnostic once a controller failed to start.
	syncCtx, syncCancel := context.WithTimeout(ctx, waitTimeout)
	defer syncCancel()
	synced := make(chan bool, 1)
	go func() {
		synced <- mgr.GetCache().WaitForCacheSync(syncCtx)
	}()
	select {
	case ok := <-synced:
		require.True(t, ok, "manager cache did not sync")
	case err := <-managerErr:
		managerErr <- err
		t.Fatalf("manager failed before the cache synced: %v", err)
	case <-syncCtx.Done():
		t.Fatalf("manager cache did not sync within %s", waitTimeout)
	}

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-managerErr:
			assert.NoError(t, err, "manager exited with an error")
		case <-time.After(30 * time.Second):
			t.Error("manager did not shut down")
		}
	})
}

func waitForAcceptedCondition(t *testing.T, name string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	reached := assert.Eventually(t, func() bool {
		gc := &gatewayv1.GatewayClass{}
		if err := k8sClient.Get(testCtx, types.NamespacedName{Name: name}, gc); err != nil {
			return false
		}
		cond := apimeta.FindStatusCondition(gc.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
		return cond != nil && cond.Status == status && cond.Reason == reason
	}, 30*time.Second, 100*time.Millisecond, "GatewayClass %q never reached Accepted=%s/%s", name, status, reason)
	if !reached {
		t.Fatalf("GatewayClass %q conditions: %s", name, formatConditions(getGatewayClass(t, name).Status.Conditions))
	}
}

func createGatewayClass(t *testing.T, name string, controllerName gatewayv1.GatewayController, ref *gatewayv1.ParametersReference) *gatewayv1.GatewayClass {
	t.Helper()
	gc := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: controllerName,
			ParametersRef:  ref,
		},
	}
	require.NoError(t, k8sClient.Create(testCtx, gc), "create GatewayClass %q", name)
	requireCleanup(t, gc)
	return gc
}

func reconcileGatewayClass(t *testing.T, name string) {
	t.Helper()
	reconciler := &gateway.GatewayClassReconciler{Client: k8sClient}
	_, err := reconciler.Reconcile(testCtx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	require.NoError(t, err, "reconcile GatewayClass %q", name)
}

func getGatewayClass(t *testing.T, name string) *gatewayv1.GatewayClass {
	t.Helper()
	gc := &gatewayv1.GatewayClass{}
	require.NoError(t, k8sClient.Get(testCtx, types.NamespacedName{Name: name}, gc), "get GatewayClass %q", name)
	return gc
}

func acceptedCondition(t *testing.T, gc *gatewayv1.GatewayClass) *metav1.Condition {
	t.Helper()
	cond := apimeta.FindStatusCondition(gc.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	require.NotNil(t, cond, "GatewayClass %q has no Accepted condition: %s", gc.Name, formatConditions(gc.Status.Conditions))
	return cond
}

func formatConditions(conditions []metav1.Condition) string {
	out := make([]string, 0, len(conditions))
	for _, c := range conditions {
		out = append(out, fmt.Sprintf("%s=%s/%s(%q)", c.Type, c.Status, c.Reason, c.Message))
	}
	return "[" + strings.Join(out, ", ") + "]"
}
