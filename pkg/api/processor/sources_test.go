// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"context"
	"fmt"
	"slices"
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

func TestSourceObjectsValidateTargets(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sourceNS  string
		targetNS  string
		version   string
		wantError bool
	}{
		{"selected source", "tenant-a", "tenant-a", "v1", true},
		{"other API version", "tenant-a", "tenant-a", "v2", true},
		{"different namespace", "tenant-a", "tenant-b", "v1", false},
		{"cluster source", "", "", "v1", true},
		{"cluster source with logical target namespace", "", "tenant-a", "v1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := &SourceObjects{}
			sources.Insert(gvk.ResourceKey{Version: "v1", Kind: "ConfigMap", Namespace: tc.sourceNS, Name: "config"})
			obj := policyConfigMap(tc.targetNS, "config")
			obj.SetAPIVersion(tc.version)
			before := obj.DeepCopy()
			acc := Accumulator{}
			AccumulatorAdd(acc, gvk.NewResourceID(obj, "tenant-a", "raw"), AccumulatorObject{Object: obj})
			if tc.wantError {
				require.ErrorContains(t, sources.ValidateTargets(acc), "conflicts with a selected source")
			} else {
				require.NoError(t, sources.ValidateTargets(acc))
			}
			require.Equal(t, before, obj)
			var absent *SourceObjects
			require.NoError(t, absent.ValidateTargets(acc))
			require.NoError(t, (&SourceObjects{}).ValidateTargets(acc))
			require.NoError(t, sources.ValidateTargets(Accumulator{"nil": nil, "empty": {}, "objects": {Objects: &[]AccumulatorObject{{}, {Object: &unstructured.Unstructured{}}}}}))
		})
	}
}

func TestSourceConflictPreventsPruningAndScopedApply(t *testing.T) {
	source := policyConfigMap("target", "source")
	removed := policyConfigMap("other", "removed")
	p, c := policyProcessor(source, removed)
	sources := &SourceObjects{}
	key, _ := gvk.KeyFromUnstructured(source)
	sources.Insert(key)
	current := meta.ProcessedItems{{ResourceID: gvk.NewResourceID(removed, "tenant-a", "raw"), LastApply: metav1.Now(), Created: true}}
	before := slices.Clone(current)
	acc := Accumulator{}
	AccumulatorAdd(acc, gvk.NewResourceID(source, "tenant-a", "raw"), AccumulatorObject{Object: source})
	opts := ProcessorOptions{Sources: sources, Prune: true}
	require.ErrorContains(t, p.Reconcile(t.Context(), logr.Discard(), c, &current, acc, opts), "conflicts with a selected source")
	require.Equal(t, before, current)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(removed), removed))
	items, err := p.ReconcileNamespace(t.Context(), logr.Discard(), c, current, acc, opts, Scope{Tenant: "tenant-a", Namespace: "target"})
	require.ErrorContains(t, err, "conflicts with a selected source")
	require.Empty(t, items)
	// Entries outside the requested scope remain irrelevant to bootstrap.
	_, err = p.ReconcileNamespace(t.Context(), logr.Discard(), c, current, acc, opts, Scope{Tenant: "tenant-b", Namespace: "target"})
	require.NoError(t, err)
	require.Empty(t, c.applies)
	require.Zero(t, c.metadataPatches)
}

func BenchmarkSourceTargetValidation(b *testing.B) {
	for _, count := range []int{1, 32, 1024} {
		for _, mode := range []string{"skip", "allow", "deny"} {
			b.Run(fmt.Sprintf("items=%d/%s", count, mode), func(b *testing.B) {
				sources := &SourceObjects{}
				acc := Accumulator{}
				for i := range count {
					name := fmt.Sprintf("config-%d", i)
					obj := policyConfigMap("target", name)
					AccumulatorAdd(acc, gvk.NewResourceID(obj, "tenant-a", "replica"), AccumulatorObject{Object: obj})
					if mode != "skip" {
						namespace := "source"
						if mode == "deny" {
							namespace = "target"
						}
						sources.Insert(gvk.ResourceKey{Version: "v1", Kind: "ConfigMap", Namespace: namespace, Name: name})
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					err := sources.ValidateTargets(acc)
					if (err != nil) != (mode == "deny") {
						b.Fatal(err)
					}
				}
			})
		}
	}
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

func TestSelectedSourceReleasesSiblingOrigins(t *testing.T) {
	for _, scenario := range []string{"exclusive", "other parent", "active sibling"} {
		t.Run(scenario, func(t *testing.T) {
			obj := policyConfigMap("target", "source")
			obj.SetUID("source-uid")
			obj.SetLabels(map[string]string{meta.CreatedByCapsuleLabel: meta.ValueControllerReplications, meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications, meta.ReplicationProtectionLabel: meta.ValueTrue, meta.ProtectedByCapsuleLabel: meta.ValueControllerReplications})
			prefix := meta.ReplicationFieldOwnerPrefix("parent", "system")
			var processed meta.ProcessedItems
			var fields []metav1.ManagedFieldsEntry
			known := map[string]struct{}{}
			for _, origin := range []string{"0/raw-0", "1/raw-0"} {
				item := meta.ObjectReferenceStatus{ResourceID: gvk.NewResourceID(obj, "tenant-a", origin), LastApply: metav1.Now(), Created: true, Policy: &apiruntime.ResourceTemplatePolicy{Deletion: apiruntime.ResourceDeletionPolicyRemove}}
				processed = append(processed, item)
				manager := prefix + "/" + item.FieldOwner("")
				known[manager] = struct{}{}
				fields = append(fields, metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1", FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:data":{"f:key":{}}}`)}})
			}
			if scenario == "other parent" {
				other := fields[0].DeepCopy()
				other.Manager = meta.ReplicationFieldOwnerPrefix("other-parent", "other-system") + "/target/tenant-a/0/raw-0/"
				known[other.Manager] = struct{}{}
				fields = append(fields, *other)
			}
			obj.SetManagedFields(fields)
			p, c := policyProcessor(obj)
			// This deliberately retains the persisted sibling records for both
			// calls, as the authoritative resolver does until status is written.
			p.ReplicationOwners = func(context.Context, *unstructured.Unstructured, string) (map[string]struct{}, error) {
				return known, nil
			}
			sources := &SourceObjects{}
			key, _ := gvk.KeyFromUnstructured(obj)
			sources.Insert(key)
			opts := ProcessorOptions{Sources: sources, FieldOwnerPrefix: prefix, Prune: true}
			if scenario == "active sibling" {
				opts.Sources = nil
				processed[0].Policy.Deletion = apiruntime.ResourceDeletionPolicyOrphan
				acc := Accumulator{processed[1].GetKey(""): &AccumulatorItem{}}
				require.Zero(t, p.pruneProcessedItems(t.Context(), logr.Discard(), c, &processed, acc, opts))
				require.Len(t, processed, 1)
			} else {
				require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), c, &processed, Accumulator{}, opts))
				require.Empty(t, processed)
			}
			actual := policyConfigMap("target", "source")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(obj), actual))
			require.Equal(t, obj.GetUID(), actual.GetUID())
			require.Equal(t, obj.Object["data"], actual.Object["data"])
			for label := range obj.GetLabels() {
				require.Equal(t, scenario != "exclusive", actual.GetLabels()[label] != "", label)
			}
			require.Len(t, known, len(fields), "cleanup must not mutate the resolver's returned set")
		})
	}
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
