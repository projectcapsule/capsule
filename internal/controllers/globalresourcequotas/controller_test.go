// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package globalresourcequotas

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/metrics"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/selectors"
)

func TestObserveUsageTracksTotalAndNamespaces(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := capsulev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	hard := corev1.ResourceList{
		corev1.ResourceRequestsCPU:    resource.MustParse("8"),
		corev1.ResourceRequestsMemory: resource.MustParse("16Gi"),
	}
	quota := &capsulev1beta2.GlobalResourceQuota{
		Name: "shared", UID: types.UID("quota-uid"),
		Spec: capsulev1beta2.GlobalResourceQuotaSpec{
			Quota: corev1.ResourceQuotaSpec{Hard: hard},
		},
	}
	namespaceA := corev1.Namespace{
		Name:   "a",
		Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive},
	}
	namespaceB := corev1.Namespace{
		Name:   "b",
		Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive},
	}
	resourceQuotaA := observedResourceQuota(quota, namespaceA.Name, corev1.ResourceList{
		corev1.ResourceRequestsCPU:    resource.MustParse("2"),
		corev1.ResourceRequestsMemory: resource.MustParse("3Gi"),
	})
	resourceQuotaB := observedResourceQuota(quota, namespaceB.Name, corev1.ResourceList{
		corev1.ResourceRequestsCPU:    resource.MustParse("1"),
		corev1.ResourceRequestsMemory: resource.MustParse("4Gi"),
	})

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(quota, resourceQuotaA, resourceQuotaB).
		Build()
	controller := &Controller{Client: cl, reader: cl}

	status, initialized, err := controller.observeUsage(
		context.Background(),
		quota,
		[]corev1.Namespace{namespaceB, namespaceA},
	)
	if err != nil {
		t.Fatalf("observeUsage() error = %v", err)
	}
	if !initialized {
		t.Fatal("observeUsage() initialized = false, want true")
	}
	if status.NamespaceSize != 2 || len(status.NamespaceUsage) != 2 {
		t.Fatalf("namespace status = size %d usage %#v", status.NamespaceSize, status.NamespaceUsage)
	}
	if status.Namespaces[0] != "a" || status.Namespaces[1] != "b" {
		t.Fatalf("ordered namespaces = %#v, want [a b]", status.Namespaces)
	}
	assertResource(t, status.Total.Used, corev1.ResourceRequestsCPU, "3")
	assertResource(t, status.Total.Used, corev1.ResourceRequestsMemory, "7Gi")
	assertResource(t, status.Total.Available, corev1.ResourceRequestsCPU, "5")
	assertResource(t, status.NamespaceUsage["b"].Used, corev1.ResourceRequestsMemory, "4Gi")
}

func TestReconcileLedgerStatusConsumesObservedUsage(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	expires := metav1.NewTime(now.Add(time.Minute))
	current := &capsulev1beta2.QuantityLedgerResourceQuotaStatus{
		Used: corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse("0")},
		Reservations: []capsulev1beta2.QuantityLedgerResourceQuotaReservation{{
			ID:        "request",
			Delta:     corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse("2")},
			ExpiresAt: &expires,
		}},
	}

	next := reconcileLedgerStatus(
		current,
		3,
		[]string{"a", "b"},
		corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse("1")},
		true,
		now,
	)

	if len(next.Reservations) != 1 {
		t.Fatalf("reservations = %d, want 1", len(next.Reservations))
	}
	assertResource(t, next.Reservations[0].Delta, corev1.ResourceRequestsCPU, "1")
	assertResource(t, next.Used, corev1.ResourceRequestsCPU, "1")
	assertResource(t, next.Allocated, corev1.ResourceRequestsCPU, "2")
	if next.ObservedGeneration != 3 || len(next.Namespaces) != 2 {
		t.Fatalf("ledger snapshot = generation %d, namespaces %#v", next.ObservedGeneration, next.Namespaces)
	}
}

func TestMatchingNamespaceSelectorsUseOR(t *testing.T) {
	t.Parallel()

	quota := &capsulev1beta2.GlobalResourceQuota{
		Spec: capsulev1beta2.GlobalResourceQuotaSpec{
			NamespaceSelectors: []selectors.NamespaceSelector{
				{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}},
				{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "b"}}},
			},
		},
	}
	namespace := &corev1.Namespace{
		Name: "b", Labels: map[string]string{"team": "b"},
	}

	cl := fake.NewClientBuilder().WithObjects(namespace).Build()
	matched, err := selectors.GetNamespacesMatchingSelectors(
		context.Background(),
		cl,
		quota.Spec.NamespaceSelectors,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(matched) != 1 || matched[0].Name != namespace.Name {
		t.Fatalf("matched namespaces = %#v, want b", matched)
	}
}

func TestProjectedResourceQuotaSpecExposesGlobalRemainingCapacity(t *testing.T) {
	t.Parallel()

	quota := corev1.ResourceQuotaSpec{
		Hard: corev1.ResourceList{
			corev1.ResourceRequestsCPU:    resource.MustParse("10"),
			corev1.ResourceRequestsMemory: resource.MustParse("4Gi"),
		},
		Scopes: []corev1.ResourceQuotaScope{corev1.ResourceQuotaScopeNotTerminating},
	}
	status := &capsulev1beta2.GlobalResourceQuotaStatus{
		Total: capsulev1beta2.GlobalResourceQuotaUsage{
			Available: corev1.ResourceList{
				corev1.ResourceRequestsCPU:    resource.MustParse("4"),
				corev1.ResourceRequestsMemory: resource.MustParse("0"),
			},
		},
		NamespaceUsage: capsulev1beta2.GlobalResourceQuotaNamespaceUsage{
			"team-a": {
				Used: corev1.ResourceList{
					corev1.ResourceRequestsCPU:    resource.MustParse("2"),
					corev1.ResourceRequestsMemory: resource.MustParse("5Gi"),
				},
			},
		},
	}

	projected := projectedResourceQuotaSpec(quota, status, "team-a")

	assertResource(t, projected.Hard, corev1.ResourceRequestsCPU, "6")
	assertResource(t, projected.Hard, corev1.ResourceRequestsMemory, "5Gi")
	if len(projected.Scopes) != 1 || projected.Scopes[0] != corev1.ResourceQuotaScopeNotTerminating {
		t.Fatalf("projected scopes = %#v, want NotTerminating", projected.Scopes)
	}

	// The desired shared limit remains immutable while projecting a namespace's
	// native hard values.
	assertResource(t, quota.Hard, corev1.ResourceRequestsCPU, "10")
	assertResource(t, quota.Hard, corev1.ResourceRequestsMemory, "4Gi")
}

func observedResourceQuota(
	quota *capsulev1beta2.GlobalResourceQuota,
	namespace string,
	used corev1.ResourceList,
) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		Name:      quota.GetResourceQuotaName(),
		Namespace: namespace,
		Status: corev1.ResourceQuotaStatus{
			Hard: quota.Spec.Quota.Hard.DeepCopy(),
			Used: used.DeepCopy(),
		},
	}
}

func assertResource(
	t *testing.T,
	resources corev1.ResourceList,
	name corev1.ResourceName,
	want string,
) {
	t.Helper()

	got := resources[name]
	if got.Cmp(resource.MustParse(want)) != 0 {
		t.Fatalf("%s = %s, want %s", name, got.String(), want)
	}
}

func TestGlobalResourceQuotaDeletion(t *testing.T) {
	for _, dependentsExist := range []bool{false, true} {
		t.Run(fmt.Sprintf("dependentsExist=%t", dependentsExist), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, capsulev1beta2.AddToScheme(scheme))
			quota := &capsulev1beta2.GlobalResourceQuota{
				Name: "quota", UID: "quota-uid", Finalizers: []string{"test.projectcapsule.dev/hold"},
				Spec: capsulev1beta2.GlobalResourceQuotaSpec{
					Quota:              corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceConfigMaps: resource.MustParse("2")}},
					NamespaceSelectors: []selectors.NamespaceSelector{{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{meta.TenantLabel: "tenant-a"}}}},
				},
			}
			gets := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(quota, &corev1.Namespace{Name: "a", Labels: map[string]string{meta.TenantLabel: "tenant-a"}}).
				WithStatusSubresource(quota, &capsulev1beta2.QuantityLedger{}, &corev1.ResourceQuota{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						gets++
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			r := &Controller{Client: c, reader: c, log: logr.Discard(), metrics: metrics.NewGlobalResourceQuotaRecorder()}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(quota)}
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			ledgerKey := client.ObjectKey{Namespace: configuration.ControllerNamespace(), Name: quota.GetLedgerName()}
			ledger := &capsulev1beta2.QuantityLedger{}
			require.NoError(t, c.Get(t.Context(), ledgerKey, ledger))
			require.Equal(t, quota.UID, ledger.Spec.TargetRef.UID)

			// A live quota must still repair a missing ledger.
			require.NoError(t, c.Delete(t.Context(), ledger))
			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), ledgerKey, ledger))
			projectedKey := client.ObjectKey{Namespace: "a", Name: quota.GetResourceQuotaName()}
			projected := &corev1.ResourceQuota{}
			require.NoError(t, c.Get(t.Context(), projectedKey, projected))
			if dependentsExist {
				ledger.Labels = map[string]string{"preserved": "value"}
				require.NoError(t, c.Update(t.Context(), ledger))
				projected.Labels = map[string]string{"preserved": "value"}
				require.NoError(t, c.Update(t.Context(), projected))
			} else {
				require.NoError(t, c.Delete(t.Context(), ledger))
				require.NoError(t, c.Delete(t.Context(), projected))
			}
			require.NoError(t, c.Delete(t.Context(), quota))
			require.NoError(t, c.Get(t.Context(), req.NamespacedName, quota))
			require.NotNil(t, quota.DeletionTimestamp)
			before := quota.DeepCopy()

			gets = 0
			result, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, reconcile.Result{}, result)
			require.Equal(t, 1, gets, "a terminating quota must not read or ensure dependents")
			currentLedger := &capsulev1beta2.QuantityLedger{}
			ledgerErr := c.Get(t.Context(), ledgerKey, currentLedger)
			currentProjected := &corev1.ResourceQuota{}
			projectedErr := c.Get(t.Context(), projectedKey, currentProjected)
			if dependentsExist {
				require.NoError(t, ledgerErr)
				require.NoError(t, projectedErr)
				require.Equal(t, ledger, currentLedger)
				require.Equal(t, projected, currentProjected)
			} else {
				require.True(t, apierrors.IsNotFound(ledgerErr), "terminating quota recreated its ledger: %v", ledgerErr)
				require.True(t, apierrors.IsNotFound(projectedErr), "terminating quota recreated its ResourceQuota: %v", projectedErr)
			}
			require.NoError(t, c.Get(t.Context(), req.NamespacedName, quota))
			require.Equal(t, before, quota)
		})
	}
}

func TestGlobalResourceQuotaReadError(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))
	readErr := errors.New("quota read failed")
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readErr
		},
	}).Build()
	r := &Controller{Client: c}
	_, err := r.Reconcile(t.Context(), reconcile.Request{Name: "quota"})
	require.ErrorIs(t, err, readErr)
}

func TestGlobalResourceQuotaNotFound(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &Controller{Client: c, metrics: metrics.NewGlobalResourceQuotaRecorder()}
	result, err := r.Reconcile(t.Context(), reconcile.Request{Name: "quota"})
	require.NoError(t, err)
	require.Equal(t, reconcile.Result{}, result)
	ledgers := &capsulev1beta2.QuantityLedgerList{}
	require.NoError(t, c.List(t.Context(), ledgers))
	require.Empty(t, ledgers.Items)
}
