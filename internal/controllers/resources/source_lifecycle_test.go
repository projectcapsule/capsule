// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package resources

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/processor"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/template"
)

func TestFullReconciliationProtectsSelectedSources(t *testing.T) {
	for _, scenario := range []string{"promote replica", "release failure", "delete after release failure", "colliding sources", "split blocks", "reversed split blocks"} {
		t.Run(scenario, func(t *testing.T) {
			_, collector, _ := tenantResourceTemplateFixture(t)
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, capsulev1beta2.AddToScheme(scheme))
			tenant := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid", Status: capsulev1beta2.TenantStatus{Namespaces: []string{"a", "b", "c"}}}
			other := &capsulev1beta2.Tenant{Name: "tenant-b", UID: "tenant-b-uid", Status: capsulev1beta2.TenantStatus{Namespaces: []string{"other"}}}
			input := &corev1.ConfigMap{Name: "config", Namespace: "a", UID: "input-uid", Data: map[string]string{"value": "original"}}
			foreign := &corev1.ConfigMap{Name: input.Name, Namespace: "other", UID: "foreign-uid", Data: map[string]string{"value": "foreign"}}
			objects := []client.Object{tenant, other, input, foreign}
			for _, name := range []string{"a", "b", "c", "other"} {
				owner := tenant
				if name == "other" {
					owner = other
				}
				objects = append(objects, &corev1.Namespace{Name: name, Labels: map[string]string{meta.TenantLabel: owner.Name, "profile": "selected"}, OwnerReferences: []metav1.OwnerReference{{APIVersion: capsulev1beta2.GroupVersion.String(), Kind: "Tenant", Name: owner.Name, UID: owner.UID}}})
			}
			failRelease, deletes := false, 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithReturnManagedFields().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					obj.SetUID(types.UID(obj.GetNamespace() + "/" + obj.GetName()))
					return c.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if failRelease && obj.GetNamespace() == "b" && patch.Type() == types.JSONPatchType {
						return apierrors.NewServiceUnavailable("release unavailable")
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			r := &namespacedResourceController{client: c, collector: NewCollector(c, collector.mapper), processor: processor.Processor{GatherClient: c, Mapper: collector.mapper}}
			parent := &capsulev1beta2.TenantResource{Name: "replicate", Namespace: "a", Spec: capsulev1beta2.TenantResourceSpec{TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
				PruningOnDelete: new(true), Settings: capsulev1beta2.TenantResourceCommonSpecSettings{Adopt: new(false), Force: new(false)},
				Resources: []capsulev1beta2.ResourceSpec{{Policy: &apiruntime.ResourceReplicationPolicy{Protect: new(true)}, NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": "selected"}}, NamespacedItems: []template.ResourceReference{{APIVersion: "v1", Kind: "ConfigMap", Name: input.Name, Namespace: input.Namespace}}}},
			}}}
			require.NoError(t, r.reconcile(t.Context(), c, parent, nil))
			require.Len(t, parent.Status.ProcessedItems, 2)
			promoted := &corev1.ConfigMap{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "b", Name: input.Name}, promoted))
			before := promoted.DeepCopy()
			parent.Spec.Resources[0].NamespacedItems[0].Namespace = "b"
			if scenario == "colliding sources" || scenario == "split blocks" || scenario == "reversed split blocks" {
				promoted.Data["value"] = "second source"
				require.NoError(t, c.Update(t.Context(), promoted))
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(promoted), promoted))
				before = promoted.DeepCopy()
				reference := template.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Name: input.Name, Namespace: "a"}
				wantError := "ambiguous replication sources"
				if scenario == "colliding sources" {
					parent.Spec.Resources[0].NamespacedItems = append(parent.Spec.Resources[0].NamespacedItems, reference)
				} else {
					// Even a policy permitting adoption and forced content writes
					// must not authorize overwriting selected inputs.
					parent.Spec.Resources[0].Policy = &apiruntime.ResourceReplicationPolicy{Creation: apiruntime.ResourceCreationPolicyMerge, Force: true, Protect: new(false)}
					block := *parent.Spec.Resources[0].DeepCopy()
					block.NamespacedItems = []template.ResourceReference{reference}
					parent.Spec.Resources = append(parent.Spec.Resources, block)
					if scenario == "reversed split blocks" {
						parent.Spec.Resources[0], parent.Spec.Resources[1] = parent.Spec.Resources[1], parent.Spec.Resources[0]
					}
					wantError = "conflicts with a selected source"
				}
				inventory := slices.Clone(parent.Status.ProcessedItems)
				var snapshots []*corev1.ConfigMap
				for _, namespace := range []string{"a", "b", "c", "other"} {
					obj := &corev1.ConfigMap{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: input.Name}, obj))
					snapshots = append(snapshots, obj)
				}
				for range 20 {
					require.ErrorContains(t, r.reconcile(t.Context(), c, parent, nil), wantError)
				}
				require.Equal(t, inventory, parent.Status.ProcessedItems)
				for _, snapshot := range snapshots {
					actual := &corev1.ConfigMap{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(snapshot), actual))
					require.Equal(t, snapshot, actual)
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(promoted), promoted))
				require.Equal(t, before, promoted)
				require.Zero(t, deletes)
				return
			}
			// Keep the original input outside the new destination profile.
			ns := &corev1.Namespace{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "a"}, ns))
			ns.Labels["profile"] = "source"
			require.NoError(t, c.Update(t.Context(), ns))
			if scenario == "release failure" || scenario == "delete after release failure" {
				failRelease = true
				require.ErrorContains(t, r.reconcile(t.Context(), c, parent, nil), "pruning of 1 resources failed")
				require.Len(t, parent.Status.ProcessedItems, 2, "retain cleanup records until release succeeds")
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(promoted), promoted))
				require.Equal(t, before, promoted)
				for _, item := range parent.Status.ProcessedItems {
					if item.Namespace == "b" {
						require.True(t, item.Policy.ShouldOrphan())
					}
				}
				require.False(t, parent.Spec.Resources[0].Policy.ShouldOrphan(), "cleanup must copy the policy before changing it")
				failRelease = false
				if scenario == "delete after release failure" {
					parent.DeletionTimestamp = new(metav1.Now())
					require.NoError(t, r.reconcile(t.Context(), c, parent, nil))
					require.Empty(t, parent.Status.ProcessedItems)
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(promoted), promoted))
					require.Equal(t, before.UID, promoted.UID)
					require.Equal(t, before.Data, promoted.Data)
					require.NotContains(t, promoted.Labels, meta.ReplicationProtectionLabel)
					return
				}
			}
			require.NoError(t, r.reconcile(t.Context(), c, parent, nil))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(promoted), promoted))
			require.Equal(t, before.UID, promoted.UID)
			require.Equal(t, before.Data, promoted.Data)
			require.NotContains(t, promoted.Labels, meta.ReplicationProtectionLabel)
			require.NotContains(t, promoted.Labels, meta.CreatedByCapsuleLabel)
			require.Len(t, parent.Status.ProcessedItems, 1)
			require.Equal(t, "c", parent.Status.ProcessedItems[0].Namespace)
			require.Zero(t, deletes)
			parent.DeletionTimestamp = new(metav1.Now())
			require.NoError(t, r.reconcile(t.Context(), c, parent, nil))
			require.Empty(t, parent.Status.ProcessedItems)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(promoted), promoted))
			require.Equal(t, before.Data, promoted.Data)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(foreign), foreign))
			require.Equal(t, map[string]string{"value": "foreign"}, foreign.Data)
		})
	}
}
