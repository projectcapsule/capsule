// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/projectcapsule/capsule/pkg/api/meta"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
)

func TestProcessorBoundedFieldManagerLifecycle(t *testing.T) {
	for _, origin := range []string{"0/raw-0", "0/generator-0-7"} {
		t.Run(origin, func(t *testing.T) {
			namespace, tenant := strings.Repeat("n", 63), strings.Repeat("t", 63)
			validate := func(manager string) error {
				if errors := metav1validation.ValidateFieldManager(manager, field.NewPath("fieldManager")); len(errors) > 0 {
					return errors.ToAggregate()
				}
				return nil
			}
			c := fake.NewClientBuilder().WithObjects(&corev1.Namespace{Name: namespace}).WithReturnManagedFields().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if err := validate((&client.CreateOptions{}).ApplyOptions(opts).FieldManager); err != nil {
						return err
					}
					return c.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := validate((&client.PatchOptions{}).ApplyOptions(opts).FieldManager); err != nil {
						return err
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			p, _ := policyProcessor()
			p.GatherClient = c
			opts := ProcessorOptions{FieldOwnerPrefix: "3bzzrpaonu5zb", Prune: true}
			accumulate := func(origin string, data map[string]any) (Accumulator, gvk.ResourceID) {
				obj := policyConfigMap(namespace, "bounded")
				obj.Object["data"] = data
				id := gvk.NewResourceID(obj, tenant, origin)
				acc := Accumulator{}
				AccumulatorAdd(acc, id, AccumulatorObject{Object: obj, Origin: id.TenantResourceIDWithOrigin, Policy: &apiruntime.ResourceReplicationPolicy{Deletion: apiruntime.ResourceDeletionPolicyRemove}})
				return acc, id
			}
			acc, _ := accumulate(origin, map[string]any{"value": "one", "removed": "yes"})
			processed := meta.ProcessedItems{}
			require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), c, &processed, acc, opts))
			actual := policyConfigMap(namespace, "bounded")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(actual), actual))
			actual.SetUID("original-target")
			require.NoError(t, c.Update(t.Context(), actual))

			if strings.Contains(origin, "generator") {
				origin = "0/generator-0-0"
			}
			acc, id := accumulate(origin, map[string]any{"value": "two"})
			require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), c, &processed, acc, opts))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(actual), actual))
			require.EqualValues(t, "original-target", actual.GetUID())
			require.Equal(t, map[string]any{"value": "two"}, actual.Object["data"])
			require.Len(t, processed, 1)
			require.Equal(t, id, processed[0].ResourceID)
			require.Contains(t, managerNames(actual), id.FieldManager(opts.FieldOwnerPrefix))
			require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), c, &processed, Accumulator{}, opts))
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(actual), actual)))
		})
	}
}

func managerNames(obj *unstructured.Unstructured) []string {
	var managers []string
	for _, entry := range obj.GetManagedFields() {
		managers = append(managers, entry.Manager)
	}
	return managers
}
