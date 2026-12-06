// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule/pkg/api/meta"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
)

func TestSourceObjectsUsePhysicalIdentity(t *testing.T) {
	var absent *SourceObjects
	key := gvk.ResourceKey{Group: "example.io", Version: "v1", Kind: "Example", Namespace: "tenant-a", Name: "source"}
	absent.Insert(key)
	require.False(t, absent.Contains(nil))
	sources := &SourceObjects{}
	sources.Insert(key)
	require.Equal(t, "v1", key.Version)
	for _, change := range []string{"same", "version", "namespace", "name", "kind", "group"} {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("example.io/v1")
		obj.SetKind(key.Kind)
		obj.SetName(key.Name)
		obj.SetNamespace(key.Namespace)
		switch change {
		case "version":
			obj.SetAPIVersion("example.io/v2")
		case "namespace":
			obj.SetNamespace("tenant-b")
		case "name":
			obj.SetName("other")
		case "kind":
			obj.SetKind("Other")
		case "group":
			obj.SetAPIVersion("other.io/v1")
		}
		require.Equal(t, change == "same" || change == "version", sources.Contains(obj), change)
	}
	require.False(t, sources.Contains(nil))
	require.False(t, sources.Contains(&unstructured.Unstructured{}))
}

func TestSelectedSourceOrphansWhileOtherObjectsArePruned(t *testing.T) {
	owner := &metav1.OwnerReference{APIVersion: "capsule.clastix.io/v1beta2", Kind: "GlobalTenantResource", Name: "parent", UID: "parent-uid"}
	var objects []client.Object
	var processed meta.ProcessedItems
	sources := &SourceObjects{}
	for _, name := range []string{"source", "removed"} {
		obj := policyConfigMap("target", name)
		obj.SetUID(types.UID("uid-" + name))
		obj.SetOwnerReferences([]metav1.OwnerReference{*owner})
		obj.SetLabels(map[string]string{meta.CreatedByCapsuleLabel: meta.ValueControllerReplications, meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications})
		objects = append(objects, obj)
		processed = append(processed, meta.ObjectReferenceStatus{ResourceID: gvk.NewResourceID(obj, "tenant-a", "replica"), LastApply: metav1.Now(), Created: true, Policy: &apiruntime.ResourceTemplatePolicy{Deletion: apiruntime.ResourceDeletionPolicyRemove}})
		if name == "source" {
			key, valid := gvk.KeyFromUnstructured(obj)
			require.True(t, valid)
			sources.Insert(key)
		}
	}
	p, c := policyProcessor(objects...)
	require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), c, &processed, Accumulator{}, ProcessorOptions{Sources: sources, FieldOwnerPrefix: "test", Prune: true, Owner: owner}))
	require.Empty(t, processed)
	retained := policyConfigMap("target", "source")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(retained), retained))
	require.Equal(t, "uid-source", string(retained.GetUID()))
	require.Equal(t, map[string]any{"key": "value"}, retained.Object["data"])
	require.Empty(t, retained.GetOwnerReferences())
	require.NotContains(t, retained.GetLabels(), meta.CreatedByCapsuleLabel)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKey{Namespace: "target", Name: "removed"}, policyConfigMap("target", "removed"))))
}

func BenchmarkProcessorSourceRelease(b *testing.B) {
	owner := &metav1.OwnerReference{APIVersion: "capsule.clastix.io/v1beta2", Kind: "GlobalTenantResource", Name: "parent", UID: "parent-uid"}
	for _, count := range []int{1, 32} {
		b.Run(fmt.Sprintf("sources=%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				var objects []client.Object
				var processed meta.ProcessedItems
				sources := &SourceObjects{}
				for j := range count {
					obj := policyConfigMap("target", fmt.Sprintf("source-%d", j))
					obj.SetOwnerReferences([]metav1.OwnerReference{*owner})
					obj.SetLabels(map[string]string{meta.CreatedByCapsuleLabel: meta.ValueControllerReplications})
					objects = append(objects, obj)
					processed = append(processed, meta.ObjectReferenceStatus{ResourceID: gvk.NewResourceID(obj, "tenant-a", "replica"), LastApply: metav1.Now(), Created: true})
					key, _ := gvk.KeyFromUnstructured(obj)
					sources.Insert(key)
				}
				p, c := policyProcessor(objects...)
				b.StartTimer()
				if err := p.Reconcile(b.Context(), logr.Discard(), c, &processed, Accumulator{}, ProcessorOptions{Sources: sources, Owner: owner, Prune: true, FieldOwnerPrefix: "test"}); err != nil {
					b.Fatal(err)
				}
				if len(processed) != 0 || c.metadataPatches != count {
					b.Fatalf("release did not complete: %d remaining, %d metadata patches", len(processed), c.metadataPatches)
				}
			}
		})
	}
}
