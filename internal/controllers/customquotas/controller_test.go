// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package customquotas

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/internal/metrics"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/quota"
)

func customQuotaTestReconciler(t testing.TB, c client.Client, global bool) reconcile.Reconciler {
	t.Helper()
	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), k8smeta.RESTScopeNamespace)
	cel, err := cache.NewCELCache()
	require.NoError(t, err)
	if global {
		return &clusterCustomQuotaClaimController{
			Client: c, reader: c, log: logr.Discard(), mapper: mapper,
			metrics:       metrics.NewGlobalCustomQuotaRecorder(),
			jsonPathCache: cache.NewJSONPathCache(), celCache: cel,
			targetsCache: cache.NewCompiledTargetsCache[string](),
		}
	}

	return &customQuotaClaimController{
		Client: c, reader: c, log: logr.Discard(), mapper: mapper,
		metrics:       metrics.NewCustomQuotaRecorder(),
		jsonPathCache: cache.NewJSONPathCache(), celCache: cel,
		targetsCache: cache.NewCompiledTargetsCache[string](),
	}
}

func customQuotaTestObject(global bool) client.Object {
	spec := capsulev1beta2.CustomQuotaSpec{
		Limit: resource.MustParse("2"), Options: &capsulev1beta2.CustomQuotaOptionsSpec{},
		Sources: []capsulev1beta2.CustomQuotaSpecSource{{APIVersion: "v1", Kind: "ConfigMap", Operation: quota.OpCount}},
	}
	if global {
		return &capsulev1beta2.GlobalCustomQuota{Name: "quota", UID: "quota-uid", Finalizers: []string{"test.projectcapsule.dev/hold"}, Spec: capsulev1beta2.GlobalCustomQuotaSpec{CustomQuotaSpec: spec}}
	}

	return &capsulev1beta2.CustomQuota{Name: "quota", Namespace: "tenant-a", UID: "quota-uid", Finalizers: []string{"test.projectcapsule.dev/hold"}, Spec: spec}
}

func TestCustomQuotaDeletion(t *testing.T) {
	for _, global := range []bool{false, true} {
		for _, ledgerExists := range []bool{false, true} {
			t.Run(fmt.Sprintf("global=%t/ledgerExists=%t", global, ledgerExists), func(t *testing.T) {
				scheme := runtime.NewScheme()
				require.NoError(t, corev1.AddToScheme(scheme))
				require.NoError(t, capsulev1beta2.AddToScheme(scheme))
				obj := customQuotaTestObject(global)
				gets := 0
				c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).
					WithStatusSubresource(&capsulev1beta2.CustomQuota{}, &capsulev1beta2.GlobalCustomQuota{}, &capsulev1beta2.QuantityLedger{}).
					WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							gets++
							return c.Get(ctx, key, obj, opts...)
						},
					}).Build()
				r := customQuotaTestReconciler(t, c, global)
				req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err)

				ledgerKey := client.ObjectKey{Namespace: obj.GetNamespace(), Name: obj.GetName()}
				if global {
					ledgerKey.Namespace = configuration.ControllerNamespace()
				}
				ledger := &capsulev1beta2.QuantityLedger{}
				require.NoError(t, c.Get(t.Context(), ledgerKey, ledger))
				require.Equal(t, obj.GetUID(), ledger.Spec.TargetRef.UID)

				// A live quota must still repair a missing ledger.
				require.NoError(t, c.Delete(t.Context(), ledger))
				_, err = r.Reconcile(t.Context(), req)
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), ledgerKey, ledger))

				if ledgerExists {
					// Termination must not repair drift on an existing dependent either.
					ledger.Labels = map[string]string{"preserved": "value"}
					require.NoError(t, c.Update(t.Context(), ledger))
				} else {
					require.NoError(t, c.Delete(t.Context(), ledger))
				}
				require.NoError(t, c.Delete(t.Context(), obj))
				require.NoError(t, c.Get(t.Context(), req.NamespacedName, obj))
				require.NotNil(t, obj.GetDeletionTimestamp())
				before := obj.DeepCopyObject()

				gets = 0
				result, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err)
				require.Equal(t, reconcile.Result{}, result)
				require.Equal(t, 1, gets, "a terminating quota must only be read, without reading or ensuring dependents")
				currentLedger := &capsulev1beta2.QuantityLedger{}
				err = c.Get(t.Context(), ledgerKey, currentLedger)
				if ledgerExists {
					require.NoError(t, err)
					require.Equal(t, ledger, currentLedger)
				} else {
					require.True(t, apierrors.IsNotFound(err), "terminating quota recreated its ledger: %v", err)
				}
				require.NoError(t, c.Get(t.Context(), req.NamespacedName, obj))
				require.Equal(t, before, obj)
			})
		}
	}
}

func TestCustomQuotaReadError(t *testing.T) {
	for _, global := range []bool{false, true} {
		t.Run(fmt.Sprintf("global=%t", global), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, capsulev1beta2.AddToScheme(scheme))
			readErr := errors.New("quota read failed")
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return readErr
				},
			}).Build()
			r := customQuotaTestReconciler(t, c, global)
			_, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(customQuotaTestObject(global))})
			require.ErrorIs(t, err, readErr)
		})
	}
}

func TestCustomQuotaNotFound(t *testing.T) {
	for _, global := range []bool{false, true} {
		t.Run(fmt.Sprintf("global=%t", global), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, capsulev1beta2.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			r := customQuotaTestReconciler(t, c, global)
			result, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(customQuotaTestObject(global))})
			require.NoError(t, err)
			require.Equal(t, reconcile.Result{}, result)
			ledgers := &capsulev1beta2.QuantityLedgerList{}
			require.NoError(t, c.List(t.Context(), ledgers))
			require.Empty(t, ledgers.Items)
		})
	}
}
