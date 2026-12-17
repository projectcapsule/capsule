// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
	"github.com/projectcapsule/capsule/pkg/runtime/indexers/tenantresource"
	"github.com/projectcapsule/capsule/pkg/runtime/ssa"
)

func TestObjectForProcessedItem(t *testing.T) {
	t.Parallel()

	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, k8smeta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, k8smeta.RESTScopeRoot)

	p := &Processor{Mapper: mapper}

	t.Run("keeps namespace for namespaced resource", func(t *testing.T) {
		t.Parallel()

		obj, err := p.objectForProcessedItem(meta.ObjectReferenceStatus{
			Version:   "v1",
			Kind:      "Secret",
			Namespace: "tenant-a",
			Name:      "example",
		})
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}

		if obj.GetNamespace() != "tenant-a" {
			t.Fatalf("expected namespace tenant-a, got %q", obj.GetNamespace())
		}
	})

	t.Run("drops tracking namespace for mapped cluster scoped resource", func(t *testing.T) {
		t.Parallel()

		obj, err := p.objectForProcessedItem(meta.ObjectReferenceStatus{
			Version:   "v1",
			Kind:      "Namespace",
			Namespace: "tenant-a",
			Name:      "example",
		})
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}

		if obj.GetNamespace() != "" {
			t.Fatalf("expected empty namespace, got %q", obj.GetNamespace())
		}
	})

	t.Run("uses status flag without mapper lookup", func(t *testing.T) {
		t.Parallel()

		obj, err := (&Processor{}).objectForProcessedItem(meta.ObjectReferenceStatus{
			Version:       "v1",
			Kind:          "UnknownClusterKind",
			Namespace:     "tenant-a",
			Name:          "example",
			ClusterScoped: true,
		})
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}

		if obj.GetNamespace() != "" {
			t.Fatalf("expected empty namespace, got %q", obj.GetNamespace())
		}
	})
}

func TestFailAndRecord(t *testing.T) {
	t.Parallel()

	processed := meta.ProcessedItems{}
	itemErrors := 0
	item := meta.ObjectReferenceStatus{
		Version: "v1",
		Kind:    "Secret",
		Name:    "example",
		Status:  metav1.ConditionTrue,
	}

	if failAndRecord(&processed, &itemErrors, item, "prefix: ", nil) {
		t.Fatal("expected nil error to be ignored")
	}

	if itemErrors != 0 {
		t.Fatalf("expected no item errors, got %d", itemErrors)
	}

	if failAndRecord(&processed, &itemErrors, item, "prefix: ", errors.New("boom")) != true {
		t.Fatal("expected error to be recorded")
	}

	if itemErrors != 1 {
		t.Fatalf("expected one item error, got %d", itemErrors)
	}

	got := processed.GetItem(item.ResourceID)
	if got == nil {
		t.Fatal("expected processed item to be recorded")
	}

	if got.Status != metav1.ConditionFalse {
		t.Fatalf("expected status False, got %q", got.Status)
	}

	if got.Message != "prefix: boom" {
		t.Fatalf("expected message %q, got %q", "prefix: boom", got.Message)
	}
}

func TestProcessorScopeMatches(t *testing.T) {
	t.Parallel()

	scope := Scope{Tenant: "tenant-a", Namespace: "ns-a"}

	for _, tc := range []struct {
		name string
		id   gvk.ResourceID
		want bool
	}{
		{
			name: "same tenant and namespace",
			id:   resourceID("tenant-a", "ns-a", "settings"),
			want: true,
		},
		{
			name: "other namespace",
			id:   resourceID("tenant-a", "ns-b", "settings"),
			want: false,
		},
		{
			name: "other tenant",
			id:   resourceID("tenant-b", "ns-a", "settings"),
			want: false,
		},
		{
			name: "no namespace",
			id:   resourceID("tenant-a", "", "settings"),
			want: false,
		},
	} {
		if got := scope.Matches(tc.id); got != tc.want {
			t.Fatalf("%s: expected %v, got %v", tc.name, tc.want, got)
		}
	}
}

func TestScopedAccumulator(t *testing.T) {
	t.Parallel()

	inScope := resourceID("tenant-a", "ns-a", "settings")
	otherNs := resourceID("tenant-a", "ns-b", "settings")
	otherTnt := resourceID("tenant-b", "ns-a", "settings")

	acc := Accumulator{
		inScope.GetKey(""):  {Resource: inScope},
		otherNs.GetKey(""):  {Resource: otherNs},
		otherTnt.GetKey(""): {Resource: otherTnt},
		"empty":             nil,
	}

	scoped, ignored := scopedAccumulator(acc, Scope{Tenant: "tenant-a", Namespace: "ns-a"})

	if len(scoped) != 1 {
		t.Fatalf("expected a single scoped item, got %d", len(scoped))
	}

	if scoped[inScope.GetKey("")] == nil {
		t.Fatal("expected the in scope item to be retained")
	}

	if ignored != 2 {
		t.Fatalf("expected 2 ignored items, got %d", ignored)
	}

	// The nil entry is dropped without being accounted as ignored.
	if _, ok := scoped["empty"]; ok {
		t.Fatal("expected the empty entry to be dropped")
	}
}

func TestReconcileNamespaceRequiresNamespace(t *testing.T) {
	t.Parallel()

	items, err := (&Processor{}).ReconcileNamespace(
		context.Background(),
		logr.Discard(),
		nil,
		nil,
		Accumulator{},
		ProcessorOptions{},
		Scope{Tenant: "tenant-a"},
	)
	if err == nil {
		t.Fatal("expected an error for a scope without a Namespace")
	}

	if items != nil {
		t.Fatalf("expected no processed item, got %+v", items)
	}
}

func TestReconcileNamespaceSeedsScopeOnly(t *testing.T) {
	t.Parallel()

	inScope := resourceID("tenant-a", "ns-a", "settings")
	otherNs := resourceID("tenant-a", "ns-b", "settings")

	current := meta.ProcessedItems{
		{ResourceID: otherNs, Created: true},
		{ResourceID: inScope, Created: true},
	}

	// An empty Accumulator reaches out to no client at all: the outcome is only made
	// of what was already tracked for the reconciled scope.
	items, err := (&Processor{}).ReconcileNamespace(
		context.Background(),
		logr.Discard(),
		nil,
		current,
		Accumulator{},
		ProcessorOptions{},
		Scope{Tenant: "tenant-a", Namespace: "ns-a"},
	)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if len(items) != 1 || items[0].ResourceID != inScope {
		t.Fatalf("expected only the in scope item, got %+v", items)
	}

	if !items[0].Created {
		t.Fatal("expected the tracked creation flag to be carried over")
	}

	if len(current) != 2 {
		t.Fatalf("expected the given items to be left untouched, got %+v", current)
	}
}

func resourceID(tenant, namespace, name string) gvk.ResourceID {
	return gvk.ResourceID{
		Tenant:    tenant,
		Version:   "v1",
		Kind:      "ConfigMap",
		Name:      name,
		Namespace: namespace,
	}
}

func TestProcessorMigratesPositionalGeneratorOriginsWithoutRecreatingObjects(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "repro-target"}}
	c := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = c

	opts := ProcessorOptions{
		FieldOwnerPrefix: "2lclct9cwq6mg",
		Prune:            true,
	}

	makeObj := func(name, val string) *unstructured.Unstructured {
		obj := policyConfigMap("repro-target", name)
		obj.Object["data"] = map[string]any{"from": val}

		return obj
	}

	// Simulate an existing cluster created before the fix with positional origins 0/generator-0-{0,1,2}.
	legacyAcc := Accumulator{}
	for idx, name := range []string{"gen-item-a", "gen-item-b", "gen-item-c"} {
		obj := makeObj(name, name)
		origin := "0/generator-0-" + string(rune('0'+idx))
		id := gvk.NewResourceID(obj, "None", origin)
		AccumulatorAdd(legacyAcc, id, AccumulatorObject{
			Object: obj,
			Origin: id.TenantResourceIDWithOrigin,
			Policy: &apiruntime.ResourceReplicationPolicy{Deletion: apiruntime.ResourceDeletionPolicyRemove},
		})
	}

	processed := meta.ProcessedItems{}
	require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), c, &processed, legacyAcc, opts))
	require.Len(t, processed, 3)

	// Assign distinct UIDs so any delete+recreate would immediately replace or clear the UID.
	uidsBefore := map[string]types.UID{
		"gen-item-a": "uid-item-a",
		"gen-item-b": "uid-item-b",
		"gen-item-c": "uid-item-c",
	}
	for name, uid := range uidsBefore {
		live := makeObj(name, "")
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), live))
		live.SetUID(uid)
		require.NoError(t, c.Update(t.Context(), live))
	}

	// Upgrade + remove gen-item-a simultaneously: surviving items now carry occurrence-0 origin 0/generator-0-0.
	upgradedAcc := Accumulator{}
	for _, name := range []string{"gen-item-b", "gen-item-c"} {
		obj := makeObj(name, name)
		id := gvk.NewResourceID(obj, "None", "0/generator-0-0")
		AccumulatorAdd(upgradedAcc, id, AccumulatorObject{
			Object: obj,
			Origin: id.TenantResourceIDWithOrigin,
			Policy: &apiruntime.ResourceReplicationPolicy{Deletion: apiruntime.ResourceDeletionPolicyRemove},
		})
	}

	require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), c, &processed, upgradedAcc, opts))
	require.Len(t, processed, 2)

	// gen-item-a was genuinely removed and must be deleted.
	deletedA := makeObj("gen-item-a", "")
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(deletedA), deletedA)))

	// gen-item-b and gen-item-c must keep their original UIDs and migrated field managers.
	for _, name := range []string{"gen-item-b", "gen-item-c"} {
		live := makeObj(name, "")
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), live))
		require.Equal(t, uidsBefore[name], live.GetUID(), "%s was recreated instead of migrated in place", name)

		item := processed.GetItem(gvk.NewResourceID(live, "None", "0/generator-0-0"))
		require.NotNil(t, item)
		require.True(t, item.Created)

		wantOwner := opts.FieldOwnerPrefix + "/" + item.FieldOwner("")
		hasMigratedOwner := false
		for _, mf := range live.GetManagedFields() {
			if mf.Manager == wantOwner {
				hasMigratedOwner = true
			}
			require.NotContains(t, mf.Manager, "0/generator-0-1/")
			require.NotContains(t, mf.Manager, "0/generator-0-2/")
		}
		require.True(t, hasMigratedOwner, "expected migrated SSA manager %q on %s", wantOwner, name)
	}
}

func makeGenTestID(namespace, name, tenant, origin string) gvk.ResourceID {
	return gvk.ResourceID{
		TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
			TenantResourceID: gvk.TenantResourceID{Tenant: tenant},
			Origin:           origin,
		},
		Version:   "v1",
		Kind:      "ConfigMap",
		Namespace: namespace,
		Name:      name,
	}
}

func makeGenTestConfigMap(namespace, name string, data map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"namespace": namespace, "name": name},
		"data":       data,
	}}
}

func TestReconcileMigratesOverlappingGeneratorSuffixesWithoutFieldConflict(t *testing.T) {
	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	c := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = c
	ctx := t.Context()

	prefix := "testprefix"
	oldID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")
	oldID2 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-2")
	owner1 := prefix + "/" + oldID1.FieldOwner("")
	owner2 := prefix + "/" + oldID2.FieldOwner("")

	frag1 := makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1"})
	require.NoError(t, c.Patch(ctx, frag1, client.Apply, client.FieldOwner(owner1)))
	frag2 := makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"second": "v2"})
	require.NoError(t, c.Patch(ctx, frag2, client.Apply, client.FieldOwner(owner2)))

	existing := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, existing))
	existing.UID = "shared-overlap-uid"
	require.NoError(t, c.Update(ctx, existing))

	now := metav1.Now()
	processed := meta.ProcessedItems{
		{
			ResourceID: oldID1,
			ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
				Type:      meta.ReadyCondition,
				Status:    metav1.ConditionTrue,
				Created:   true,
				LastApply: now,
			},
		},
		{
			ResourceID: oldID2,
			ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
				Type:      meta.ReadyCondition,
				Status:    metav1.ConditionTrue,
				Created:   false,
				LastApply: now,
			},
		},
	}

	acc := make(Accumulator)
	newID0 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-0")
	newID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")
	AccumulatorAdd(acc, newID0, AccumulatorObject{
		Origin: newID0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1-updated"}),
	})
	AccumulatorAdd(acc, newID1, AccumulatorObject{
		Origin: newID1.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"second": "v2"}),
	})

	opts := ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		Adopt:            true,
		Force:            false,
	}
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), c, &processed, acc, opts))

	after := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, after))
	require.Equal(t, types.UID("shared-overlap-uid"), after.UID)
	require.Equal(t, map[string]string{"first": "v1-updated", "second": "v2"}, after.Data)
}

func TestReconcileSharedTargetPruningPreservesMigratedSurvivorWithProductionResolver(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))

	parent := &capsulev1beta2.GlobalTenantResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "shared-gtr",
			UID:        "shared-gtr-uid",
			Finalizers: []string{meta.ControllerFinalizer},
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}

	prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, "")
	oldID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")
	oldID2 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-2")

	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, k8smeta.RESTScopeNamespace)

	globalOwnerIdx := tenantresource.FieldOwner{Obj: &capsulev1beta2.GlobalTenantResource{}}
	localOwnerIdx := tenantresource.FieldOwner{Obj: &capsulev1beta2.TenantResource{}}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mapper).
		WithObjects(ns, parent).
		WithStatusSubresource(parent).
		WithIndex(globalOwnerIdx.Object(), globalOwnerIdx.Field(), globalOwnerIdx.Func()).
		WithIndex(localOwnerIdx.Object(), localOwnerIdx.Field(), localOwnerIdx.Func()).
		WithReturnManagedFields().
		Build()

	p := &Processor{
		GatherClient:      c,
		Mapper:            mapper,
		ReplicationOwners: ssa.NewReplicationOwnerResolver(c, c),
	}

	delPolicy := &apiruntime.ResourceReplicationPolicy{Deletion: apiruntime.ResourceDeletionPolicyRemove}
	seedAcc := make(Accumulator)
	AccumulatorAdd(seedAcc, oldID1, AccumulatorObject{
		Origin: oldID1.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"kept": "yes"}),
		Policy: delPolicy,
	})
	AccumulatorAdd(seedAcc, oldID2, AccumulatorObject{
		Origin: oldID2.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"pruned": "bye"}),
		Policy: delPolicy,
	})

	seedProcessed := meta.ProcessedItems{}
	opts := ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		Adopt:            true,
		Force:            false,
		PublishStatus: func(ctx context.Context, bridge meta.ProcessedItems) error {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
				return err
			}
			latest.Status.ProcessedItems = append(meta.ProcessedItems(nil), bridge...)
			return c.Status().Update(ctx, latest)
		},
	}
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), c, &seedProcessed, seedAcc, opts))
	require.NoError(t, opts.PublishStatus(ctx, seedProcessed))

	before := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, before))
	before.UID = "shared-target-original-uid"
	require.NoError(t, c.Update(ctx, before))
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), c, &seedProcessed, seedAcc, opts))
	require.NoError(t, opts.PublishStatus(ctx, seedProcessed))

	nextAcc := make(Accumulator)
	newID0 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-0")
	AccumulatorAdd(nextAcc, newID0, AccumulatorObject{
		Origin: newID0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"kept": "yes"}),
		Policy: delPolicy,
	})

	require.NoError(t, p.Reconcile(ctx, logr.Discard(), c, &seedProcessed, nextAcc, opts))

	after := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, after))
	require.Equal(t, types.UID("shared-target-original-uid"), after.UID, "surviving shared target must not be deleted and recreated during prune")
	require.Equal(t, map[string]string{"kept": "yes"}, after.Data)
}

func TestReconcileResumesFromPublishedGeneratorBridgeWithoutPruningLiveTarget(t *testing.T) {
	t.Run("single_fragment_bridge_resume", func(t *testing.T) {
		ctx := t.Context()
		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, capsulev1beta2.AddToScheme(scheme))

		parent := &capsulev1beta2.GlobalTenantResource{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "gtr-bridge-resume",
				UID:        "gtr-bridge-resume-uid",
				Finalizers: []string{meta.ControllerFinalizer},
			},
		}
		prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, "")

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
		oldID1 := makeGenTestID("solar-prod", "surviving-cm", "solar", "0/generator-0-1")
		newID0 := makeGenTestID("solar-prod", "surviving-cm", "solar", "0/generator-0-0")

		now := metav1.Now()
		bridgedStatus := meta.ProcessedItems{
			{
				ResourceID: oldID1,
				ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
					Type:      meta.ReadyCondition,
					Status:    metav1.ConditionTrue,
					Created:   true,
					LastApply: now,
				},
			},
			{
				ResourceID: newID0,
				ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
					Type:      meta.ReadyCondition,
					Status:    metav1.ConditionTrue,
					Created:   true,
					LastApply: now,
				},
			},
		}
		parent.Status.ProcessedItems = append(meta.ProcessedItems(nil), bridgedStatus...)

		mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
		mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, k8smeta.RESTScopeNamespace)

		globalOwnerIdx := tenantresource.FieldOwner{Obj: &capsulev1beta2.GlobalTenantResource{}}
		localOwnerIdx := tenantresource.FieldOwner{Obj: &capsulev1beta2.TenantResource{}}
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithRESTMapper(mapper).
			WithObjects(ns, parent).
			WithStatusSubresource(parent).
			WithIndex(globalOwnerIdx.Object(), globalOwnerIdx.Field(), globalOwnerIdx.Func()).
			WithIndex(localOwnerIdx.Object(), localOwnerIdx.Field(), localOwnerIdx.Func()).
			WithReturnManagedFields().
			Build()

		oldOwner := prefix + "/" + oldID1.FieldOwner("")
		newOwner := prefix + "/" + newID0.FieldOwner("")
		seedObj := makeGenTestConfigMap("solar-prod", "surviving-cm", map[string]any{"val": "v1"})
		require.NoError(t, c.Patch(ctx, seedObj, client.Apply, client.FieldOwner(oldOwner)))

		before := &corev1.ConfigMap{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "surviving-cm"}, before))
		before.UID = "bridge-resume-original-uid"
		require.NoError(t, c.Update(ctx, before))

		p := &Processor{
			GatherClient:      c,
			Mapper:            mapper,
			ReplicationOwners: ssa.NewReplicationOwnerResolver(c, c),
		}

		delPolicy := &apiruntime.ResourceReplicationPolicy{Deletion: apiruntime.ResourceDeletionPolicyRemove}
		nextAcc := make(Accumulator)
		AccumulatorAdd(nextAcc, newID0, AccumulatorObject{
			Origin: newID0.TenantResourceIDWithOrigin,
			Object: makeGenTestConfigMap("solar-prod", "surviving-cm", map[string]any{"val": "v1-resumed"}),
			Policy: delPolicy,
		})

		opts := ProcessorOptions{
			FieldOwnerPrefix: prefix,
			Prune:            true,
			Adopt:            true,
			Force:            false,
			PublishStatus: func(ctx context.Context, bridge meta.ProcessedItems) error {
				latest := &capsulev1beta2.GlobalTenantResource{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
					return err
				}

				latest.Status.ProcessedItems = append(meta.ProcessedItems(nil), bridge...)

				return c.Status().Update(ctx, latest)
			},
		}

		processed := append(meta.ProcessedItems(nil), bridgedStatus...)
		require.NoError(t, p.Reconcile(ctx, logr.Discard(), c, &processed, nextAcc, opts))

		after := &corev1.ConfigMap{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "surviving-cm"}, after))
		require.Equal(t, types.UID("bridge-resume-original-uid"), after.UID, "resuming from published bridge must not delete and recreate surviving target")
		require.Equal(t, map[string]string{"val": "v1-resumed"}, after.Data)
		require.Len(t, processed, 1)
		require.Equal(t, "0/generator-0-0", processed[0].Origin)

		managers := make([]string, 0, len(after.ManagedFields))
		for _, mf := range after.ManagedFields {
			managers = append(managers, mf.Manager)
		}
		require.Contains(t, managers, newOwner)
		require.NotContains(t, managers, oldOwner)
	})

	t.Run("overlapping_fragments_bridge_resume", func(t *testing.T) {
		p, _ := policyProcessor()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
		c := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
		p.GatherClient = c
		ctx := t.Context()

		prefix := "testprefix"
		oldID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")
		oldID2 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-2")
		newID0 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-0")
		newID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")

		owner1 := prefix + "/" + oldID1.FieldOwner("")
		owner2 := prefix + "/" + oldID2.FieldOwner("")
		owner0 := prefix + "/" + newID0.FieldOwner("")

		require.NoError(t, c.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1"}), client.Apply, client.FieldOwner(owner1)))
		require.NoError(t, c.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"second": "v2"}), client.Apply, client.FieldOwner(owner2)))

		existing := &corev1.ConfigMap{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, existing))
		existing.UID = "overlap-bridge-uid"
		require.NoError(t, c.Update(ctx, existing))

		now := metav1.Now()
		processed := meta.ProcessedItems{
			{ResourceID: oldID1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
			{ResourceID: oldID2, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now}},
			{ResourceID: newID0, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
		}

		acc := make(Accumulator)
		AccumulatorAdd(acc, newID0, AccumulatorObject{Origin: newID0.TenantResourceIDWithOrigin, Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1-updated"})})
		AccumulatorAdd(acc, newID1, AccumulatorObject{Origin: newID1.TenantResourceIDWithOrigin, Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"second": "v2"})})

		opts := ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true, Adopt: true, Force: false}
		require.NoError(t, p.Reconcile(ctx, logr.Discard(), c, &processed, acc, opts))

		after := &corev1.ConfigMap{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, after))
		require.Equal(t, types.UID("overlap-bridge-uid"), after.UID)
		require.Equal(t, map[string]string{"first": "v1-updated", "second": "v2"}, after.Data)
		require.Len(t, processed, 2)

		managers := make([]string, 0, len(after.ManagedFields))
		for _, mf := range after.ManagedFields {
			managers = append(managers, mf.Manager)
		}
		require.Contains(t, managers, owner0)
		require.Contains(t, managers, owner1)
		require.NotContains(t, managers, owner2)
	})
}

func BenchmarkMigrateGeneratorOriginsUnchanged(b *testing.B) {
	const count = 10000
	for _, kind := range []string{"raw", "generator"} {
		b.Run(kind, func(b *testing.B) {
			processed := make(meta.ProcessedItems, count)
			acc := make(Accumulator, count)
			now := metav1.Now()
			for i := range count {
				origin := fmt.Sprintf("0/raw-%d", i)
				if kind == "generator" {
					origin = "0/generator-0-0"
				}
				id := makeGenTestID(fmt.Sprintf("ns-%d", i), "cm", "solar", origin)
				processed[i] = meta.ObjectReferenceStatus{
					ResourceID: id,
					ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
						Type:      meta.ReadyCondition,
						Status:    metav1.ConditionTrue,
						Created:   true,
						LastApply: now,
					},
				}
				acc[id.GetKey("")] = &AccumulatorItem{Resource: id}
			}
			p := &Processor{}
			opts := ProcessorOptions{FieldOwnerPrefix: "bench"}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if errs := p.migrateGeneratorOrigins(b.Context(), nil, &processed, acc, opts); errs != 0 {
					b.Fatalf("unexpected errors: %d", errs)
				}
			}
		})
	}
}

func TestGeneratorMigrationShrinkPrefersLiveOwnerOverUnappliedLegacyEntry(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	c := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = c
	ctx := t.Context()

	prefix := "testprefix"
	oldUnapplied := makeGenTestID("solar-prod", "surviving-cm", "solar", "0/generator-0-1")
	oldLive := makeGenTestID("solar-prod", "surviving-cm", "solar", "0/generator-0-2")
	newID0 := makeGenTestID("solar-prod", "surviving-cm", "solar", "0/generator-0-0")

	liveOwner := prefix + "/" + oldLive.FieldOwner("")
	newOwner0 := prefix + "/" + newID0.FieldOwner("")

	require.NoError(t, c.Patch(ctx, makeGenTestConfigMap("solar-prod", "surviving-cm", map[string]any{"k": "v1"}), client.Apply, client.FieldOwner(liveOwner)))
	existing := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "surviving-cm"}, existing))
	existing.UID = "partial-apply-survivor-uid"
	require.NoError(t, c.Update(ctx, existing))

	now := metav1.Now()
	processed := meta.ProcessedItems{
		{
			ResourceID: oldUnapplied,
			ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
				Type:    meta.ReadyCondition,
				Status:  metav1.ConditionFalse,
				Created: false,
				Policy:  &apiruntime.ResourceTemplatePolicy{Creation: apiruntime.ResourceCreationPolicyOwner},
			},
		},
		{
			ResourceID: oldLive,
			ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
				Type:      meta.ReadyCondition,
				Status:    metav1.ConditionTrue,
				Created:   true,
				LastApply: now,
				Policy:    &apiruntime.ResourceTemplatePolicy{Creation: apiruntime.ResourceCreationPolicyOwner},
			},
		},
	}

	acc := make(Accumulator)
	AccumulatorAdd(acc, newID0, AccumulatorObject{
		Origin: newID0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "surviving-cm", map[string]any{"k": "v2"}),
		Policy: &apiruntime.ResourceReplicationPolicy{
			Creation: apiruntime.ResourceCreationPolicyOwner,
			Deletion: apiruntime.ResourceDeletionPolicyRemove,
		},
	})

	opts := ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true}
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), c, &processed, acc, opts))

	after := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "surviving-cm"}, after))
	require.Equal(t, types.UID("partial-apply-survivor-uid"), after.UID, "surviving object must not be deleted and recreated")
	require.Equal(t, "v2", after.Data["k"])
	require.Len(t, processed, 1)
	require.Equal(t, "0/generator-0-0", processed[0].Origin)

	var managers []string
	for _, mf := range after.ManagedFields {
		managers = append(managers, mf.Manager)
	}
	require.Contains(t, managers, newOwner0)
	require.NotContains(t, managers, liveOwner)
}

func TestRenameFieldManagersPreservesUnrelatedUpdateEntriesAcrossAPIVersions(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	prefix := "testprefix"
	oldID := makeGenTestID("solar-prod", "crd-like-cm", "solar", "0/generator-0-1")
	newID := makeGenTestID("solar-prod", "crd-like-cm", "solar", "0/generator-0-0")
	oldOwner := prefix + "/" + oldID.FieldOwner("")
	newOwner := prefix + "/" + newID.FieldOwner("")

	storedFields := []metav1.ManagedFieldsEntry{
		{
			Manager:    oldOwner,
			Operation:  metav1.ManagedFieldsOperationApply,
			APIVersion: "v1",
			Time:       &now,
			FieldsType: "FieldsV1",
			FieldsV1:   &metav1.FieldsV1{Raw: []byte(`{"f:data":{"f:gen":{}}}`)},
		},
		{
			Manager:    "external-operator",
			Operation:  metav1.ManagedFieldsOperationUpdate,
			APIVersion: "example.io/v1beta1",
			Time:       &now,
			FieldsType: "FieldsV1",
			FieldsV1:   &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{"f:legacy":{}}}}`)},
		},
		{
			Manager:    "external-operator",
			Operation:  metav1.ManagedFieldsOperationUpdate,
			APIVersion: "example.io/v1",
			Time:       &now,
			FieldsType: "FieldsV1",
			FieldsV1:   &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{"f:modern":{}}}}`)},
		},
	}

	var patchedFields []metav1.ManagedFieldsEntry
	base := fake.NewClientBuilder().Build()
	capturingClient := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			u := obj.(*unstructured.Unstructured)
			u.SetResourceVersion("42")
			u.SetManagedFields(append([]metav1.ManagedFieldsEntry(nil), storedFields...))

			return nil
		},
		Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, patch client.Patch, _ ...client.PatchOption) error {
			data, err := patch.Data(nil)
			if err != nil {
				return err
			}
			var ops []struct {
				Op    string          `json:"op"`
				Path  string          `json:"path"`
				Value json.RawMessage `json:"value"`
			}
			if err := json.Unmarshal(data, &ops); err != nil {
				return err
			}
			for _, op := range ops {
				if op.Path == "/metadata/managedFields" {
					return json.Unmarshal(op.Value, &patchedFields)
				}
			}

			return nil
		},
	})

	batch := &targetMigrationBatch{
		targetKey: oldID.GetGVKKey(""),
		renames:   map[string]string{oldOwner: newOwner},
		dstOwners: map[string]struct{}{newOwner: {}},
	}
	target := makeGenTestConfigMap("solar-prod", "crd-like-cm", nil)
	require.NoError(t, (&Processor{}).renameFieldManagersInPlace(t.Context(), capturingClient, target, batch, nil))

	require.Len(t, patchedFields, 3)
	require.Equal(t, newOwner, patchedFields[0].Manager)

	extVersions := make([]string, 0, 2)
	for _, mf := range patchedFields {
		if mf.Manager == "external-operator" && mf.Operation == metav1.ManagedFieldsOperationUpdate {
			extVersions = append(extVersions, mf.APIVersion)
		}
	}
	require.ElementsMatch(t, []string{"example.io/v1beta1", "example.io/v1"}, extVersions)
}

func TestOverlappingGeneratorRenameConflictRetryDoesNotDoubleShiftConcurrentMigration(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	ctx := t.Context()

	prefix := "testprefix"
	oldID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")
	oldID2 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-2")
	newID0 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-0")
	newID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")

	owner1 := prefix + "/" + oldID1.FieldOwner("")
	owner2 := prefix + "/" + oldID2.FieldOwner("")
	owner0 := prefix + "/" + newID0.FieldOwner("")

	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1"}), client.Apply, client.FieldOwner(owner1)))
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"second": "v2"}), client.Apply, client.FieldOwner(owner2)))

	now := metav1.Now()
	persistedStatus := meta.ProcessedItems{
		{ResourceID: oldID1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
		{ResourceID: oldID2, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now}},
	}

	conflictInjected := false
	concurrentClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, patchOpts ...client.PatchOption) error {
			po := (&client.PatchOptions{}).ApplyOptions(patchOpts)
			if !conflictInjected && patch.Type() == types.JSONPatchType && po.FieldManager == meta.ResourceControllerFieldOwnerPrefix() {
				conflictInjected = true
				// Simulate a concurrent scoped/full reconciliation completing the (-1 -> -0, -2 -> -1) migration
				// and persisting the migrated status right before our JSONPatch lands.
				concurrentBatch := &targetMigrationBatch{
					targetKey: p.canonicalTargetKey(persistedStatus[0]),
					renames:   map[string]string{owner1: owner0, owner2: owner1},
					dstOwners: map[string]struct{}{owner0: {}, owner1: {}},
				}
				probe := makeGenTestConfigMap("solar-prod", "shared-cm", nil)
				require.NoError(t, p.renameFieldManagersInPlace(ctx, underlying, probe, concurrentBatch, nil))
				persistedStatus = meta.ProcessedItems{
					{ResourceID: newID0, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
					{ResourceID: newID1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now}},
				}

				return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), fmt.Errorf("concurrent migration committed"))
			}

			return underlying.Patch(ctx, obj, patch, patchOpts...)
		},
	})
	p.GatherClient = concurrentClient

	processed := append(meta.ProcessedItems(nil), persistedStatus...)
	acc := make(Accumulator)
	// Remove "first" in the next spec update after verifying both owner0 and owner1 remain distinct!
	AccumulatorAdd(acc, newID0, AccumulatorObject{
		Origin: newID0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1"}),
	})
	AccumulatorAdd(acc, newID1, AccumulatorObject{
		Origin: newID1.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"second": "v2"}),
	})

	opts := ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		PublishStatus: func(_ context.Context, bridge meta.ProcessedItems) error {
			persistedStatus = append(meta.ProcessedItems(nil), bridge...)

			return nil
		},
		ReadStatus: func(_ context.Context) (meta.ProcessedItems, error) {
			return append(meta.ProcessedItems(nil), persistedStatus...), nil
		},
	}

	require.NoError(t, p.Reconcile(ctx, logr.Discard(), concurrentClient, &processed, acc, opts))
	require.True(t, conflictInjected)

	// Both SSA managers (owner0 for first, owner1 for second) must remain present; if retry replayed
	// (-1 -> -0) a second time, owner1 would have collapsed into owner0 and left stale fields behind.
	mid := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, mid))
	var midManagers []string
	for _, mf := range mid.ManagedFields {
		midManagers = append(midManagers, mf.Manager)
	}
	require.Contains(t, midManagers, owner0)
	require.Contains(t, midManagers, owner1)
	require.NotContains(t, midManagers, owner2)

	// Now drop "second" from newID1 and verify SSA removes "second" cleanly instead of leaving an orphaned field.
	accDrop := make(Accumulator)
	AccumulatorAdd(accDrop, newID0, AccumulatorObject{
		Origin: newID0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1"}),
	})
	AccumulatorAdd(accDrop, newID1, AccumulatorObject{
		Origin: newID1.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"replacement": "v3"}),
	})
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), baseClient, &processed, accDrop, ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true}))

	finalCM := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, finalCM))
	require.Equal(t, map[string]string{"first": "v1", "replacement": "v3"}, finalCM.Data)
}

func TestInitialAttemptRevalidatesWhenPeerCompletesBeforeFirstGet(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	ctx := t.Context()

	prefix := "testprefix"
	oldID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")
	oldID2 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-2")
	newID0 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-0")
	newID1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")

	owner1 := prefix + "/" + oldID1.FieldOwner("")
	owner2 := prefix + "/" + oldID2.FieldOwner("")
	owner0 := prefix + "/" + newID0.FieldOwner("")

	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1"}), client.Apply, client.FieldOwner(owner1)))
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"second": "v2"}), client.Apply, client.FieldOwner(owner2)))

	now := metav1.Now()
	persistedStatus := meta.ProcessedItems{
		{ResourceID: oldID1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
		{ResourceID: oldID2, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now}},
	}

	peerCompleted := false
	bridgePublished := false
	concurrentClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, underlying client.WithWatch, key client.ObjectKey, obj client.Object, getOpts ...client.GetOption) error {
			if bridgePublished && !peerCompleted && key.Name == "shared-cm" {
				peerCompleted = true
				peerBatch := &targetMigrationBatch{
					targetKey: p.canonicalTargetKey(persistedStatus[0]),
					renames:   map[string]string{owner1: owner0, owner2: owner1},
					dstOwners: map[string]struct{}{owner0: {}, owner1: {}},
				}
				probe := makeGenTestConfigMap("solar-prod", "shared-cm", nil)
				require.NoError(t, p.renameFieldManagersInPlace(ctx, underlying, probe, peerBatch, nil))
				persistedStatus = meta.ProcessedItems{
					{ResourceID: newID0, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
					{ResourceID: newID1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now}},
				}
			}

			return underlying.Get(ctx, key, obj, getOpts...)
		},
	})
	p.GatherClient = concurrentClient

	processed := append(meta.ProcessedItems(nil), persistedStatus...)
	acc := make(Accumulator)
	AccumulatorAdd(acc, newID0, AccumulatorObject{
		Origin: newID0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1"}),
	})
	AccumulatorAdd(acc, newID1, AccumulatorObject{
		Origin: newID1.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"second": "v2"}),
	})

	opts := ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		PublishStatus: func(_ context.Context, bridge meta.ProcessedItems) error {
			bridgePublished = true
			persistedStatus = append(meta.ProcessedItems(nil), bridge...)

			return nil
		},
		ReadStatus: func(_ context.Context) (meta.ProcessedItems, error) {
			return append(meta.ProcessedItems(nil), persistedStatus...), nil
		},
	}

	require.NoError(t, p.Reconcile(ctx, logr.Discard(), concurrentClient, &processed, acc, opts))
	require.True(t, peerCompleted)

	mid := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, mid))
	var midManagers []string
	for _, mf := range mid.ManagedFields {
		midManagers = append(midManagers, mf.Manager)
	}
	require.Contains(t, midManagers, owner0)
	require.Contains(t, midManagers, owner1)
	require.NotContains(t, midManagers, owner2)

	accDrop := make(Accumulator)
	AccumulatorAdd(accDrop, newID0, AccumulatorObject{
		Origin: newID0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"first": "v1"}),
	})
	AccumulatorAdd(accDrop, newID1, AccumulatorObject{
		Origin: newID1.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"replacement": "v3"}),
	})
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), baseClient, &processed, accDrop, ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true}))

	finalCM := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, finalCM))
	require.Equal(t, map[string]string{"first": "v1", "replacement": "v3"}, finalCM.Data)
}

func TestPartialLiveInspectionPreservesManagerRenameForUninspectedUniqueTarget(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = baseClient
	ctx := t.Context()

	prefix := "testprefix"
	// Shared target triggers live inspection because oldCount (2) > newCount (1).
	sharedOld1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")
	sharedOld2 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-2")
	sharedNew0 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-0")

	// Unique target has oldCount (1) == newCount (1) and no destination origin in old status,
	// so collectLiveInspectionTargets skips inspecting it.
	uniqueOld := makeGenTestID("solar-prod", "unique-cm", "solar", "0/generator-0-3")
	uniqueNew := makeGenTestID("solar-prod", "unique-cm", "solar", "0/generator-0-0")

	sharedOwner2 := prefix + "/" + sharedOld2.FieldOwner("")
	uniqueOldOwner := prefix + "/" + uniqueOld.FieldOwner("")
	uniqueNewOwner := prefix + "/" + uniqueNew.FieldOwner("")

	// Only sharedOld2 owns live fields on shared-cm; uniqueOld owns live fields on unique-cm.
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"shared": "v2"}), client.Apply, client.FieldOwner(sharedOwner2)))
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "unique-cm", map[string]any{"keep": "yes", "obsolete": "drop-me"}), client.Apply, client.FieldOwner(uniqueOldOwner)))

	now := metav1.Now()
	processed := meta.ProcessedItems{
		{ResourceID: sharedOld1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now}},
		{ResourceID: sharedOld2, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
		{ResourceID: uniqueOld, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
	}

	acc := make(Accumulator)
	AccumulatorAdd(acc, sharedNew0, AccumulatorObject{
		Origin: sharedNew0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"shared": "v2"}),
	})
	AccumulatorAdd(acc, uniqueNew, AccumulatorObject{
		Origin: uniqueNew.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "unique-cm", map[string]any{"keep": "yes"}),
	})

	require.NoError(t, p.Reconcile(ctx, logr.Discard(), baseClient, &processed, acc, ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true}))

	uniqueCM := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "unique-cm"}, uniqueCM))
	require.Equal(t, map[string]string{"keep": "yes"}, uniqueCM.Data)

	var uniqueManagers []string
	for _, mf := range uniqueCM.ManagedFields {
		uniqueManagers = append(uniqueManagers, mf.Manager)
	}
	require.Contains(t, uniqueManagers, uniqueNewOwner)
	require.NotContains(t, uniqueManagers, uniqueOldOwner)
}

func TestMultiVersionGeneratorRenamesBatchTogetherInReversedInventoryOrder(t *testing.T) {
	t.Parallel()

	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "example.io", Version: "v1"},
		{Group: "example.io", Version: "v1beta1"},
	})
	mapper.AddSpecific(
		schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "Widget"},
		schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widgets"},
		schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widget"},
		k8smeta.RESTScopeNamespace,
	)
	mapper.AddSpecific(
		schema.GroupVersionKind{Group: "example.io", Version: "v1beta1", Kind: "Widget"},
		schema.GroupVersionResource{Group: "example.io", Version: "v1beta1", Resource: "widgets"},
		schema.GroupVersionResource{Group: "example.io", Version: "v1beta1", Resource: "widget"},
		k8smeta.RESTScopeNamespace,
	)

	p := &Processor{Mapper: mapper}
	prefix := "testprefix"

	makeWidget := func(version, origin string) (*unstructured.Unstructured, gvk.ResourceID) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(schema.GroupVersionKind{Group: "example.io", Version: version, Kind: "Widget"})
		u.SetNamespace("solar-prod")
		u.SetName("shared-widget")

		return u, gvk.NewResourceID(u, "solar", origin)
	}

	_, oldV1Beta1 := makeWidget("v1beta1", "0/generator-0-2")
	_, oldV1 := makeWidget("v1", "0/generator-0-1")
	objNewV1, newV1 := makeWidget("v1", "0/generator-0-0")
	objNewV1Beta1, newV1Beta1 := makeWidget("v1beta1", "0/generator-0-1")

	ownerOld2 := prefix + "/" + oldV1Beta1.FieldOwner("")
	ownerOld1 := prefix + "/" + oldV1.FieldOwner("")
	ownerNew0 := prefix + "/" + newV1.FieldOwner("")
	ownerNew1 := prefix + "/" + newV1Beta1.FieldOwner("")

	storedFields := []metav1.ManagedFieldsEntry{
		{Manager: ownerOld1, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "example.io/v1"},
		{Manager: ownerOld2, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "example.io/v1beta1"},
	}

	patchCalls := 0
	baseClient := fake.NewClientBuilder().Build()
	multiVerClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			u := obj.(*unstructured.Unstructured)
			u.SetResourceVersion("7")
			u.SetManagedFields(append([]metav1.ManagedFieldsEntry(nil), storedFields...))

			return nil
		},
		Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, patch client.Patch, _ ...client.PatchOption) error {
			patchCalls++
			data, err := patch.Data(nil)
			if err != nil {
				return err
			}
			var ops []struct {
				Op    string          `json:"op"`
				Path  string          `json:"path"`
				Value json.RawMessage `json:"value"`
			}
			if err := json.Unmarshal(data, &ops); err != nil {
				return err
			}
			for _, op := range ops {
				if op.Path == "/metadata/managedFields" {
					return json.Unmarshal(op.Value, &storedFields)
				}
			}

			return nil
		},
	})

	now := metav1.Now()
	// Reversed inventory order: -2 (v1beta1) appears before -1 (v1).
	processed := meta.ProcessedItems{
		{ResourceID: oldV1Beta1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now}},
		{ResourceID: oldV1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
	}

	acc := make(Accumulator)
	AccumulatorAdd(acc, newV1, AccumulatorObject{Origin: newV1.TenantResourceIDWithOrigin, Object: objNewV1})
	AccumulatorAdd(acc, newV1Beta1, AccumulatorObject{Origin: newV1Beta1.TenantResourceIDWithOrigin, Object: objNewV1Beta1})

	errCount := p.migrateGeneratorOrigins(t.Context(), multiVerClient, &processed, acc, ProcessorOptions{FieldOwnerPrefix: prefix})
	require.Zero(t, errCount)
	require.Equal(t, 1, patchCalls, "all served versions of the same physical resource must rename in a single atomic JSONPatch")
	require.Len(t, storedFields, 2)

	var finalManagers []string
	for _, mf := range storedFields {
		finalManagers = append(finalManagers, mf.Manager)
	}
	require.ElementsMatch(t, []string{ownerNew0, ownerNew1}, finalManagers)
}

func TestGeneratorMigrationShrinkDropsUnappliedDestinationWithoutDuplicateResourceID(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = baseClient
	ctx := t.Context()

	prefix := "testprefix"
	oldUnapplied0 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-0")
	oldLive1 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-1")
	newDesired0 := makeGenTestID("solar-prod", "shared-cm", "solar", "0/generator-0-0")

	owner1 := prefix + "/" + oldLive1.FieldOwner("")
	owner0 := prefix + "/" + newDesired0.FieldOwner("")

	// Only suffix -1 was ever applied on the cluster; suffix -0 failed before apply.
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"live": "v1"}), client.Apply, client.FieldOwner(owner1)))

	now := metav1.Now()
	processed := meta.ProcessedItems{
		{ResourceID: oldUnapplied0, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Created: false}},
		{ResourceID: oldLive1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
	}

	acc := make(Accumulator)
	AccumulatorAdd(acc, newDesired0, AccumulatorObject{
		Origin: newDesired0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-cm", map[string]any{"live": "v2"}),
	})

	require.NoError(t, p.Reconcile(ctx, logr.Discard(), baseClient, &processed, acc, ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true}))
	require.Len(t, processed, 1, "unapplied -0 must be discarded so live -1 migrating to -0 leaves no duplicate ResourceID")
	require.Equal(t, newDesired0, processed[0].ResourceID)
	require.Equal(t, metav1.ConditionTrue, processed[0].Status)

	cm := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-cm"}, cm))
	require.Equal(t, map[string]string{"live": "v2"}, cm.Data)

	var managers []string
	for _, mf := range cm.ManagedFields {
		managers = append(managers, mf.Manager)
	}
	require.Contains(t, managers, owner0)
	require.NotContains(t, managers, owner1)
}

func TestVersionReorderingAndRemovalAcrossFullReconcile(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))

	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Version: "v1"},
		{Group: "example.io", Version: "v1"},
		{Group: "example.io", Version: "v1beta1"},
	})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, k8smeta.RESTScopeRoot)
	mapper.AddSpecific(
		schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "Widget"},
		schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widgets"},
		schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widget"},
		k8smeta.RESTScopeNamespace,
	)
	mapper.AddSpecific(
		schema.GroupVersionKind{Group: "example.io", Version: "v1beta1", Kind: "Widget"},
		schema.GroupVersionResource{Group: "example.io", Version: "v1beta1", Resource: "widgets"},
		schema.GroupVersionResource{Group: "example.io", Version: "v1beta1", Resource: "widget"},
		k8smeta.RESTScopeNamespace,
	)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	globalOwnerIdx := tenantresource.FieldOwner{Obj: &capsulev1beta2.GlobalTenantResource{}}
	localOwnerIdx := tenantresource.FieldOwner{Obj: &capsulev1beta2.TenantResource{}}
	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mapper).
		WithObjects(ns).
		WithStatusSubresource(&capsulev1beta2.GlobalTenantResource{}, &capsulev1beta2.TenantResource{}).
		WithIndex(globalOwnerIdx.Object(), globalOwnerIdx.Field(), globalOwnerIdx.Func()).
		WithIndex(localOwnerIdx.Object(), localOwnerIdx.Field(), localOwnerIdx.Func()).
		WithReturnManagedFields().
		Build()

	// Multi-version proxy client storing the canonical physical Widget in v1 while serving Get/Patch/Delete across v1 and v1beta1.
	canonicalGVK := schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "Widget"}
	deleteCalls := 0
	proxyClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Create: func(ctx context.Context, underlying client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == "example.io" {
				reqGVK := u.GroupVersionKind()
				u.SetGroupVersionKind(canonicalGVK)
				err := underlying.Create(ctx, u, opts...)
				u.SetGroupVersionKind(reqGVK)

				return err
			}

			return underlying.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, underlying client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == "example.io" {
				reqGVK := u.GroupVersionKind()
				u.SetGroupVersionKind(canonicalGVK)
				err := underlying.Update(ctx, u, opts...)
				u.SetGroupVersionKind(reqGVK)

				return err
			}

			return underlying.Update(ctx, obj, opts...)
		},
		Get: func(ctx context.Context, underlying client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == "example.io" {
				reqGVK := u.GroupVersionKind()
				u.SetGroupVersionKind(canonicalGVK)
				err := underlying.Get(ctx, key, u, opts...)
				u.SetGroupVersionKind(reqGVK)

				return err
			}

			return underlying.Get(ctx, key, obj, opts...)
		},
		Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == "example.io" {
				reqGVK := u.GroupVersionKind()
				u.SetGroupVersionKind(canonicalGVK)
				if patch.Type() == types.ApplyPatchType {
					raw, rawErr := patch.Data(u)
					if rawErr != nil {
						u.SetGroupVersionKind(reqGVK)

						return rawErr
					}
					normRaw := []byte(strings.ReplaceAll(string(raw), `"apiVersion":"example.io/v1beta1"`, `"apiVersion":"example.io/v1"`))
					err := underlying.Patch(ctx, u, client.RawPatch(types.ApplyPatchType, normRaw), opts...)
					u.SetGroupVersionKind(reqGVK)

					return err
				}
				err := underlying.Patch(ctx, u, patch, opts...)
				u.SetGroupVersionKind(reqGVK)

				return err
			}

			return underlying.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, underlying client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == "example.io" {
				deleteCalls++
				u.SetGroupVersionKind(canonicalGVK)
			}

			return underlying.Delete(ctx, obj, opts...)
		},
	})

	ctx := t.Context()
	parent := &capsulev1beta2.GlobalTenantResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "gtr-version-test",
			UID:        "gtr-version-test-uid",
			Finalizers: []string{meta.ControllerFinalizer},
		},
	}
	require.NoError(t, proxyClient.Create(ctx, parent))

	p, _ := policyProcessor()
	p.Mapper = mapper
	p.GatherClient = proxyClient
	p.ReplicationOwners = ssa.NewReplicationOwnerResolver(proxyClient, proxyClient, mapper)
	prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, "")

	makeWidgetNamed := func(name, version, origin string, spec map[string]any) (*unstructured.Unstructured, gvk.ResourceID) {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "example.io/" + version,
			"kind":       "Widget",
			"metadata":   map[string]any{"name": name, "namespace": "solar-prod"},
			"spec":       spec,
		}}

		return u, gvk.NewResourceID(u, "solar", origin)
	}

	delPolicy := &apiruntime.ResourceReplicationPolicy{
		Deletion: apiruntime.ResourceDeletionPolicyRemove,
		Protect:  new(true),
	}
	opts := ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		Adopt:            true,
		Force:            true,
		PublishStatus: func(ctx context.Context, bridge meta.ProcessedItems) error {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := proxyClient.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
				return err
			}

			latest.Status.ProcessedItems = append(meta.ProcessedItems(nil), bridge...)

			return proxyClient.Status().Update(ctx, latest)
		},
		ReadStatus: func(ctx context.Context) (meta.ProcessedItems, error) {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := proxyClient.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
				return nil, err
			}

			return append(meta.ProcessedItems(nil), latest.Status.ProcessedItems...), nil
		},
	}

	// Scenario A: Equal-sized multi-version reorder (-0: v1beta1->v1, -1: v1->v1beta1) updates ResourceIDs in place.
	objInit0, idInit0 := makeWidgetNamed("shared-widget-reorder", "v1beta1", "0/generator-0-0", map[string]any{"fieldA": "alpha"})
	objInit1, idInit1 := makeWidgetNamed("shared-widget-reorder", "v1", "0/generator-0-1", map[string]any{"fieldB": "beta"})
	var processedReorder meta.ProcessedItems
	accInit := make(Accumulator)
	AccumulatorAdd(accInit, idInit0, AccumulatorObject{Origin: idInit0.TenantResourceIDWithOrigin, Object: objInit0, Policy: delPolicy})
	AccumulatorAdd(accInit, idInit1, AccumulatorObject{Origin: idInit1.TenantResourceIDWithOrigin, Object: objInit1, Policy: delPolicy})
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), proxyClient, &processedReorder, accInit, opts))
	require.NoError(t, opts.PublishStatus(ctx, processedReorder))
	require.Len(t, processedReorder, 2)

	objReorder0, idReorder0 := makeWidgetNamed("shared-widget-reorder", "v1", "0/generator-0-0", map[string]any{"fieldB": "beta"})
	objReorder1, idReorder1 := makeWidgetNamed("shared-widget-reorder", "v1beta1", "0/generator-0-1", map[string]any{"fieldA": "alpha"})
	accReorder := make(Accumulator)
	AccumulatorAdd(accReorder, idReorder0, AccumulatorObject{Origin: idReorder0.TenantResourceIDWithOrigin, Object: objReorder0, Policy: delPolicy})
	AccumulatorAdd(accReorder, idReorder1, AccumulatorObject{Origin: idReorder1.TenantResourceIDWithOrigin, Object: objReorder1, Policy: delPolicy})
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), proxyClient, &processedReorder, accReorder, opts))
	require.NoError(t, opts.PublishStatus(ctx, processedReorder))
	require.Zero(t, deleteCalls, "version reorder must update ResourceIDs in place without deleting/recreating the object")
	require.ElementsMatch(t, []gvk.ResourceID{idReorder0, idReorder1}, []gvk.ResourceID{processedReorder[0].ResourceID, processedReorder[1].ResourceID})

	// Scenario B: Migrate v1/-1 -> v1/-0 while pruning v1beta1/-2 on the same physical Widget using ReplicationFieldOwnerPrefix + NewReplicationOwnerResolver.
	objLegacy1, idLegacy1 := makeWidgetNamed("shared-widget", "v1", "0/generator-0-1", map[string]any{"fieldA": "alpha"})
	objLegacy2, idLegacy2 := makeWidgetNamed("shared-widget", "v1beta1", "0/generator-0-2", map[string]any{"fieldB": "beta"})
	var processedShrink meta.ProcessedItems
	accLegacy := make(Accumulator)
	AccumulatorAdd(accLegacy, idLegacy1, AccumulatorObject{Origin: idLegacy1.TenantResourceIDWithOrigin, Object: objLegacy1, Policy: delPolicy})
	AccumulatorAdd(accLegacy, idLegacy2, AccumulatorObject{Origin: idLegacy2.TenantResourceIDWithOrigin, Object: objLegacy2, Policy: delPolicy})
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), proxyClient, &processedShrink, accLegacy, opts))
	require.NoError(t, opts.PublishStatus(ctx, processedShrink))
	require.Len(t, processedShrink, 2)

	seeded := &unstructured.Unstructured{}
	seeded.SetGroupVersionKind(canonicalGVK)
	require.NoError(t, proxyClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-widget"}, seeded))
	seeded.SetUID("shared-widget-original-uid")
	require.NoError(t, proxyClient.Update(ctx, seeded))
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), proxyClient, &processedShrink, accLegacy, opts))
	require.NoError(t, opts.PublishStatus(ctx, processedShrink))

	objSingle0, idSingle0 := makeWidgetNamed("shared-widget", "v1", "0/generator-0-0", map[string]any{"fieldA": "alpha-survives"})
	accRemoval := make(Accumulator)
	AccumulatorAdd(accRemoval, idSingle0, AccumulatorObject{Origin: idSingle0.TenantResourceIDWithOrigin, Object: objSingle0, Policy: delPolicy})
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), proxyClient, &processedShrink, accRemoval, opts))
	require.NoError(t, opts.PublishStatus(ctx, processedShrink))
	require.Zero(t, deleteCalls, "pruning v1beta1/-2 while migrating v1/-1 to v1/-0 must resolve physical ownership across versions without deleting the shared target")
	require.Len(t, processedShrink, 1)
	require.Equal(t, idSingle0, processedShrink[0].ResourceID)

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(canonicalGVK)
	require.NoError(t, proxyClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-widget"}, live))
	require.Equal(t, types.UID("shared-widget-original-uid"), live.GetUID())
	require.Equal(t, meta.ValueControllerReplications, live.GetLabels()[meta.ProtectedByCapsuleLabel], "surviving owner must retain protection marker across version-different sibling prune")
	specMap, _, err := unstructured.NestedMap(live.Object, "spec")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"fieldA": "alpha-survives"}, specMap)
}

func TestMigrateGeneratorOriginsScalesLinearlyWithoutQuadraticStatusReads(t *testing.T) {
	t.Parallel()

	for _, targetCount := range []int{5, 25, 80} {
		t.Run(fmt.Sprintf("targets=%d", targetCount), func(t *testing.T) {
			t.Parallel()

			p, _ := policyProcessor()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
			baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
			ctx := t.Context()
			prefix := "testprefix"

			now := metav1.Now()
			processed := make(meta.ProcessedItems, 0, targetCount)
			acc := make(Accumulator, targetCount)

			for i := range targetCount {
				name := fmt.Sprintf("cm-%03d", i)
				oldID := makeGenTestID("solar-prod", name, "solar", "0/generator-0-1")
				newID := makeGenTestID("solar-prod", name, "solar", "0/generator-0-0")
				oldOwner := prefix + "/" + oldID.FieldOwner("")

				require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", name, map[string]any{"k": "v"}), client.Apply, client.FieldOwner(oldOwner)))
				processed = append(processed, meta.ObjectReferenceStatus{
					ResourceID: oldID,
					ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
						Type:      meta.ReadyCondition,
						Status:    metav1.ConditionTrue,
						Created:   true,
						LastApply: now,
					},
				})
				AccumulatorAdd(acc, newID, AccumulatorObject{
					Origin: newID.TenantResourceIDWithOrigin,
					Object: makeGenTestConfigMap("solar-prod", name, map[string]any{"k": "v"}),
				})
			}

			persisted := append(meta.ProcessedItems(nil), processed...)
			readStatusCalls := 0
			publishCalls := 0
			getCalls := 0
			patchCalls := 0

			countingClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				Get: func(ctx context.Context, underlying client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					getCalls++

					return underlying.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patchCalls++

					return underlying.Patch(ctx, obj, patch, opts...)
				},
			})

			opts := ProcessorOptions{
				FieldOwnerPrefix: prefix,
				PublishStatus: func(_ context.Context, bridge meta.ProcessedItems) error {
					publishCalls++
					persisted = append(meta.ProcessedItems(nil), bridge...)

					return nil
				},
				ReadStatus: func(_ context.Context) (meta.ProcessedItems, error) {
					readStatusCalls++

					return append(meta.ProcessedItems(nil), persisted...), nil
				},
			}

			errCount := p.migrateGeneratorOrigins(ctx, countingClient, &processed, acc, opts)
			require.Zero(t, errCount)
			require.Equal(t, 1, publishCalls)
			require.Equal(t, 1, readStatusCalls, "ReadStatus must be fetched once and indexed across all migrated targets")
			require.Equal(t, targetCount, getCalls)
			require.Equal(t, targetCount, patchCalls)
		})
	}
}

func TestGeneratorMigrationPreservesDisjointOrphanedDestinationFieldsAndRejectsInvalidCollision(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = baseClient
	ctx := t.Context()
	prefix := "testprefix"

	oldID := makeGenTestID("solar-prod", "shared-orphan-cm", "solar", "0/generator-0-1")
	newID := makeGenTestID("solar-prod", "shared-orphan-cm", "solar", "0/generator-0-0")
	oldOwner := prefix + "/" + oldID.FieldOwner("")
	dstOwner := prefix + "/" + newID.FieldOwner("")

	// Orphaned destination manager owns disjoint key "orphan" (no inventory entry),
	// while legacy -1 owns "legacy" and is now migrating to -0 with desired {"desired": "v2"}.
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-orphan-cm", map[string]any{"orphan": "stale"}), client.Apply, client.FieldOwner(dstOwner)))
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-orphan-cm", map[string]any{"legacy": "v1"}), client.Apply, client.FieldOwner(oldOwner)))

	now := metav1.Now()
	processed := meta.ProcessedItems{
		{ResourceID: oldID, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
	}
	acc := make(Accumulator)
	AccumulatorAdd(acc, newID, AccumulatorObject{
		Origin: newID.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-orphan-cm", map[string]any{"desired": "v2"}),
	})

	require.NoError(t, p.Reconcile(ctx, logr.Discard(), baseClient, &processed, acc, ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true}))

	cm := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-orphan-cm"}, cm))
	require.Equal(t, map[string]string{"desired": "v2"}, cm.Data, "merged FieldsV1 union must allow subsequent SSA apply to prune both legacy and orphaned destination keys")

	// Sub-case B: incompatible or corrupt FieldsV1 on colliding destination must be rejected before patching.
	badOldID := makeGenTestID("solar-prod", "bad-orphan-cm", "solar", "0/generator-0-1")
	badNewID := makeGenTestID("solar-prod", "bad-orphan-cm", "solar", "0/generator-0-0")
	badOldOwner := prefix + "/" + badOldID.FieldOwner("")
	badDstOwner := prefix + "/" + badNewID.FieldOwner("")

	patchAttempted := false
	guardClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok || key.Name != "bad-orphan-cm" {
				return nil
			}
			u.SetResourceVersion("7")
			u.SetManagedFields([]metav1.ManagedFieldsEntry{
				{Manager: badDstOwner, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1", FieldsType: "FieldsV1", FieldsV1: nil},
				{Manager: badOldOwner, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1", FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:data":{"f:k":{}}}`)},
			})

			return nil
		},
		Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patchAttempted = true

			return underlying.Patch(ctx, obj, patch, opts...)
		},
	})

	badProcessed := meta.ProcessedItems{
		{ResourceID: badOldID, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
	}
	badAcc := make(Accumulator)
	AccumulatorAdd(badAcc, badNewID, AccumulatorObject{
		Origin: badNewID.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "bad-orphan-cm", map[string]any{"k": "v2"}),
	})

	errCount := p.migrateGeneratorOrigins(ctx, guardClient, &badProcessed, badAcc, ProcessorOptions{FieldOwnerPrefix: prefix})
	require.Equal(t, 1, errCount)
	require.False(t, patchAttempted, "unmergeable manager collision must be rejected before issuing JSONPatch")
	require.Equal(t, badOldID, badProcessed[0].ResourceID)
}

func TestGeneratorMigrationRenameFailurePreservesTargetResourceIDsAcrossReplaceScope(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = baseClient
	ctx := t.Context()
	prefix := "testprefix"

	oldLive1 := makeGenTestID("solar-prod", "shared-fail-cm", "solar", "0/generator-0-1")
	oldUnapplied2 := makeGenTestID("solar-prod", "shared-fail-cm", "solar", "0/generator-0-2")
	newDesired0 := makeGenTestID("solar-prod", "shared-fail-cm", "solar", "0/generator-0-0")
	newDesired1 := makeGenTestID("solar-prod", "shared-fail-cm", "solar", "0/generator-0-1")

	ownerLive1 := prefix + "/" + oldLive1.FieldOwner("")
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "shared-fail-cm", map[string]any{"live": "v1"}), client.Apply, client.FieldOwner(ownerLive1)))

	now := metav1.Now()
	persisted := meta.ProcessedItems{
		{ResourceID: oldLive1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now}},
		{ResourceID: oldUnapplied2, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Created: false}},
	}

	acc := make(Accumulator)
	AccumulatorAdd(acc, newDesired0, AccumulatorObject{
		Origin: newDesired0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-fail-cm", map[string]any{"live": "v2"}),
	})
	AccumulatorAdd(acc, newDesired1, AccumulatorObject{
		Origin: newDesired1.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "shared-fail-cm", map[string]any{"extra": "v2"}),
	})

	failingClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
			return fmt.Errorf("injected rename patch failure")
		},
	})

	scopedOut, err := p.ReconcileNamespace(
		ctx,
		logr.Discard(),
		failingClient,
		persisted,
		acc,
		ProcessorOptions{FieldOwnerPrefix: prefix},
		Scope{Tenant: "solar", Namespace: "solar-prod"},
	)
	require.Error(t, err)
	require.Len(t, scopedOut, 2)
	require.Equal(t, oldLive1, scopedOut[0].ResourceID, "live -1 must keep its ResourceID when rename fails")
	require.Equal(t, oldUnapplied2, scopedOut[1].ResourceID, "unapplied -2 must not advance to -1 when the target rename batch fails")

	published := append(meta.ProcessedItems(nil), persisted...)
	published.ReplaceScope("solar", "solar-prod", scopedOut)
	require.Len(t, published, 2)
	require.Equal(t, oldLive1, published[0].ResourceID)
	require.True(t, published[0].Created, "live manager Created state must not be overwritten by unapplied entry")
	require.Equal(t, now.Time, published[0].LastApply.Time, "live manager LastApply must not be lost after ReplaceScope")
	require.Equal(t, oldUnapplied2, published[1].ResourceID)
	require.False(t, published[1].Created)

	// Follow-up retry with working client must now complete the rename cleanly.
	retryOut, retryErr := p.ReconcileNamespace(
		ctx,
		logr.Discard(),
		baseClient,
		published,
		acc,
		ProcessorOptions{FieldOwnerPrefix: prefix},
		Scope{Tenant: "solar", Namespace: "solar-prod"},
	)
	require.NoError(t, retryErr)
	require.Len(t, retryOut, 2)

	cm := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "shared-fail-cm"}, cm))
	require.Equal(t, map[string]string{"live": "v2", "extra": "v2"}, cm.Data, "retry after failed patch must migrate -1 -> -0 without SSA field conflict")
	ownerDesired0 := prefix + "/" + newDesired0.FieldOwner("")
	var mgrs []string
	for _, mf := range cm.ManagedFields {
		mgrs = append(mgrs, mf.Manager)
	}
	require.Contains(t, mgrs, ownerDesired0, "migrated -0 field manager must own the live target")
	require.Contains(t, mgrs, ownerLive1, "newly applied -1 entry must also be applied cleanly")
}

func TestGeneratorMigrationRecoversCommittedWriteWithLostStatusResponse(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = baseClient
	ctx := t.Context()
	prefix := "testprefix"

	oldCommittedID := makeGenTestID("solar-prod", "adopted-lost-resp-cm", "solar", "0/generator-0-1")
	newDesiredID := makeGenTestID("solar-prod", "adopted-lost-resp-cm", "solar", "0/generator-0-0")
	oldOwner := prefix + "/" + oldCommittedID.FieldOwner("")
	newOwner := prefix + "/" + newDesiredID.FieldOwner("")

	// SSA write committed on the API server under oldOwner, but response was lost so status still has Created=false and zero LastApply.
	require.NoError(t, baseClient.Patch(ctx, makeGenTestConfigMap("solar-prod", "adopted-lost-resp-cm", map[string]any{"legacyKey": "v1", "shared": "v1"}), client.Apply, client.FieldOwner(oldOwner)))

	processed := meta.ProcessedItems{
		{
			ResourceID: oldCommittedID,
			ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
				Type:    meta.ReadyCondition,
				Status:  metav1.ConditionFalse,
				Created: false,
			},
		},
	}

	acc := make(Accumulator)
	AccumulatorAdd(acc, newDesiredID, AccumulatorObject{
		Origin: newDesiredID.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "adopted-lost-resp-cm", map[string]any{"shared": "v2"}),
	})

	// Force=false must succeed without field conflict because live inspection detects oldOwner and renames it to newOwner.
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), baseClient, &processed, acc, ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true, Force: false}))

	cm := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "adopted-lost-resp-cm"}, cm))
	require.Equal(t, map[string]string{"shared": "v2"}, cm.Data)
	require.Len(t, processed, 1)
	require.False(t, processed[0].Created, "adopted target must not be marked Created=true during lost-status recovery")
	require.False(t, processed[0].LastApply.IsZero(), "applied evidence must be recovered")

	var mgrs []string
	for _, mf := range cm.ManagedFields {
		mgrs = append(mgrs, mf.Manager)
	}
	require.Contains(t, mgrs, newOwner)
	require.NotContains(t, mgrs, oldOwner)
}

func TestGeneratorMigrationGainingSameTargetDocumentMigratesNonCanonicalLegacySuffix(t *testing.T) {
	t.Parallel()

	p, _ := policyProcessor()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().WithObjects(ns).WithReturnManagedFields().Build()
	p.GatherClient = baseClient
	ctx := t.Context()
	prefix := "testprefix"

	// Legacy positional generator emitted another object at -0 and this ConfigMap at -1.
	// After upgrade, this target emits two documents (-0 and -1), so old -1 key is still in acc,
	// yet legacy -1 must migrate to -0 before owner-only/Force=false apply runs.
	legacyID1 := makeGenTestID("solar-prod", "gained-doc-cm", "solar", "0/generator-0-1")
	newID0 := makeGenTestID("solar-prod", "gained-doc-cm", "solar", "0/generator-0-0")
	newID1 := makeGenTestID("solar-prod", "gained-doc-cm", "solar", "0/generator-0-1")
	legacyOwner1 := prefix + "/" + legacyID1.FieldOwner("")
	newOwner0 := prefix + "/" + newID0.FieldOwner("")
	newOwner1 := prefix + "/" + newID1.FieldOwner("")

	seedCM := makeGenTestConfigMap("solar-prod", "gained-doc-cm", map[string]any{"shared": "v1", "obsolete": "drop"})
	seedCM.SetLabels(map[string]string{
		meta.CreatedByCapsuleLabel:    meta.ValueControllerReplications,
		meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications,
	})
	require.NoError(t, baseClient.Patch(ctx, seedCM, client.Apply, client.FieldOwner(legacyOwner1)))

	// Also test with Created=false & zero LastApply to verify collectLiveInspectionTargets inspects non-canonical layouts!
	processed := meta.ProcessedItems{
		{
			ResourceID: legacyID1,
			ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
				Type:    meta.ReadyCondition,
				Status:  metav1.ConditionFalse,
				Created: false,
			},
		},
	}

	ownerOnlyPolicy := &apiruntime.ResourceReplicationPolicy{
		Creation: apiruntime.ResourceCreationPolicyOwner,
		Deletion: apiruntime.ResourceDeletionPolicyRemove,
		Force:    false,
	}
	acc := make(Accumulator)
	AccumulatorAdd(acc, newID0, AccumulatorObject{
		Origin: newID0.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "gained-doc-cm", map[string]any{"shared": "v2"}),
		Policy: ownerOnlyPolicy,
	})
	AccumulatorAdd(acc, newID1, AccumulatorObject{
		Origin: newID1.TenantResourceIDWithOrigin,
		Object: makeGenTestConfigMap("solar-prod", "gained-doc-cm", map[string]any{"addedDoc": "v2"}),
		Policy: ownerOnlyPolicy,
	})

	require.NoError(t, p.Reconcile(ctx, logr.Discard(), baseClient, &processed, acc, ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		Force:            false,
		Adopt:            false,
	}))

	cm := &corev1.ConfigMap{}
	require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "gained-doc-cm"}, cm))
	require.Equal(t, map[string]string{"shared": "v2", "addedDoc": "v2"}, cm.Data)

	var mgrs []string
	for _, mf := range cm.ManagedFields {
		mgrs = append(mgrs, mf.Manager)
	}
	require.Contains(t, mgrs, newOwner0)
	require.Contains(t, mgrs, newOwner1)
}

func TestGeneratorMigrationDeduplicatesVersionChangingBridgeAliasesOnRevalidationAndRecovery(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))

	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "example.io", Version: "v1"},
		{Group: "example.io", Version: "v1beta1"},
		corev1.SchemeGroupVersion,
	})
	mapper.Add(schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "Widget"}, k8smeta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "example.io", Version: "v1beta1", Kind: "Widget"}, k8smeta.RESTScopeNamespace)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Namespace"), k8smeta.RESTScopeRoot)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "solar-prod"}}
	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(ns).
		WithStatusSubresource(&capsulev1beta2.GlobalTenantResource{}).
		WithReturnManagedFields().
		Build()

	canonicalGVK := schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "Widget"}
	proxyClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Create: func(ctx context.Context, underlying client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == "example.io" {
				reqGVK := u.GroupVersionKind()
				u.SetGroupVersionKind(canonicalGVK)
				err := underlying.Create(ctx, u, opts...)
				u.SetGroupVersionKind(reqGVK)

				return err
			}

			return underlying.Create(ctx, obj, opts...)
		},
		Get: func(ctx context.Context, underlying client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == "example.io" {
				reqGVK := u.GroupVersionKind()
				u.SetGroupVersionKind(canonicalGVK)
				err := underlying.Get(ctx, key, u, opts...)
				u.SetGroupVersionKind(reqGVK)

				return err
			}

			return underlying.Get(ctx, key, obj, opts...)
		},
		Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == "example.io" {
				reqGVK := u.GroupVersionKind()
				u.SetGroupVersionKind(canonicalGVK)
				if patch.Type() == types.ApplyPatchType {
					raw, rawErr := patch.Data(u)
					if rawErr != nil {
						u.SetGroupVersionKind(reqGVK)

						return rawErr
					}
					normRaw := []byte(strings.ReplaceAll(string(raw), `"apiVersion":"example.io/v1beta1"`, `"apiVersion":"example.io/v1"`))
					err := underlying.Patch(ctx, u, client.RawPatch(types.ApplyPatchType, normRaw), opts...)
					u.SetGroupVersionKind(reqGVK)

					return err
				}
				err := underlying.Patch(ctx, u, patch, opts...)
				u.SetGroupVersionKind(reqGVK)

				return err
			}

			return underlying.Patch(ctx, obj, patch, opts...)
		},
	})

	ctx := t.Context()
	parent := &capsulev1beta2.GlobalTenantResource{
		ObjectMeta: metav1.ObjectMeta{Name: "gtr-alias-dedup", UID: "gtr-alias-dedup-uid"},
	}
	require.NoError(t, proxyClient.Create(ctx, parent))

	p, _ := policyProcessor()
	p.Mapper = mapper
	p.GatherClient = proxyClient
	p.ReplicationOwners = ssa.NewReplicationOwnerResolver(proxyClient, proxyClient, mapper)
	prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, "")

	makeWidget := func(version, origin string, spec map[string]any) (*unstructured.Unstructured, gvk.ResourceID) {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "example.io/" + version,
			"kind":       "Widget",
			"metadata":   map[string]any{"name": "alias-widget", "namespace": "solar-prod"},
			"spec":       spec,
		}}

		return u, gvk.NewResourceID(u, "solar", origin)
	}

	// Old layout: v1/-1 and v1beta1/-2 both live on the same physical Widget.
	objOld1, idOld1 := makeWidget("v1", "0/generator-0-1", map[string]any{"a": "v1"})
	objOld2, idOld2 := makeWidget("v1beta1", "0/generator-0-2", map[string]any{"b": "v1"})
	ownerOld1 := prefix + "/" + idOld1.FieldOwner("")
	ownerOld2 := prefix + "/" + idOld2.FieldOwner("")
	require.NoError(t, proxyClient.Patch(ctx, objOld1, client.Apply, client.FieldOwner(ownerOld1)))
	require.NoError(t, proxyClient.Patch(ctx, objOld2, client.Apply, client.FieldOwner(ownerOld2)))

	// Desired layout: v1beta1/-0 and v1beta1/-1 (so bridge publishes both v1/-1 and v1beta1/-1 aliases for manager -1!).
	objNew0, idNew0 := makeWidget("v1beta1", "0/generator-0-0", map[string]any{"a": "v2"})
	objNew1, idNew1 := makeWidget("v1beta1", "0/generator-0-1", map[string]any{"b": "v2"})
	ownerNew0 := prefix + "/" + idNew0.FieldOwner("")
	ownerNew1 := prefix + "/" + idNew1.FieldOwner("")

	protectedPol := &apiruntime.ResourceTemplatePolicy{Protect: new(true)}
	now := metav1.Now()
	seedStatus := meta.ProcessedItems{
		{ResourceID: idOld1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now, Policy: protectedPol}},
		{ResourceID: idOld2, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now, Policy: protectedPol}},
	}

	var publishedBridge meta.ProcessedItems
	opts := ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		Force:            false,
		Adopt:            true,
		PublishStatus: func(ctx context.Context, bridge meta.ProcessedItems) error {
			publishedBridge = append(meta.ProcessedItems(nil), bridge...)
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := proxyClient.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
				return err
			}
			latest.Status.ProcessedItems = append(meta.ProcessedItems(nil), bridge...)

			return proxyClient.Status().Update(ctx, latest)
		},
		ReadStatus: func(ctx context.Context) (meta.ProcessedItems, error) {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := proxyClient.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
				return nil, err
			}

			return append(meta.ProcessedItems(nil), latest.Status.ProcessedItems...), nil
		},
	}

	acc := make(Accumulator)
	AccumulatorAdd(acc, idNew0, AccumulatorObject{Origin: idNew0.TenantResourceIDWithOrigin, Object: objNew0})
	AccumulatorAdd(acc, idNew1, AccumulatorObject{Origin: idNew1.TenantResourceIDWithOrigin, Object: objNew1})

	// Part 1: Status-callback revalidation during live migration must rename BOTH -1 -> -0 and -2 -> -1.
	itemsRun1 := append(meta.ProcessedItems(nil), seedStatus...)
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), proxyClient, &itemsRun1, acc, opts))
	require.NotEmpty(t, publishedBridge, "version-changing migration must publish bridge")

	checkLive := &unstructured.Unstructured{}
	checkLive.SetGroupVersionKind(canonicalGVK)
	require.NoError(t, proxyClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "alias-widget"}, checkLive))
	var mgrs1 []string
	for _, mf := range checkLive.GetManagedFields() {
		mgrs1 = append(mgrs1, mf.Manager)
	}
	require.Contains(t, mgrs1, ownerNew0)
	require.Contains(t, mgrs1, ownerNew1)
	require.NotContains(t, mgrs1, ownerOld2, "-2 must not be omitted by aliased -1 pairing")

	// Part 2: Simulate controller crash right after publishing the aliased bridge (before rename PATCH),
	// then recover from the persisted bridge on restart.
	require.NoError(t, proxyClient.Delete(ctx, checkLive))
	objCrash1, _ := makeWidget("v1", "0/generator-0-1", map[string]any{"a": "v1"})
	objCrash2, _ := makeWidget("v1beta1", "0/generator-0-2", map[string]any{"b": "v1"})
	require.NoError(t, proxyClient.Patch(ctx, objCrash1, client.Apply, client.FieldOwner(ownerOld1)))
	require.NoError(t, proxyClient.Patch(ctx, objCrash2, client.Apply, client.FieldOwner(ownerOld2)))

	// Persist the exact pre-rename aliased bridge (containing v1/-1, v1beta1/-2, v1beta1/-0, v1beta1/-1) with unapplied new alias.
	bridgeCrash := meta.ProcessedItems{
		{ResourceID: idOld1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now, Policy: protectedPol}},
		{ResourceID: idOld2, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: false, LastApply: now, Policy: protectedPol}},
		{ResourceID: idNew0, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now, Policy: protectedPol}},
		{ResourceID: idNew1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Created: false}},
	}
	require.NoError(t, opts.PublishStatus(ctx, bridgeCrash))

	itemsRecovered := append(meta.ProcessedItems(nil), bridgeCrash...)
	require.NoError(t, p.Reconcile(ctx, logr.Discard(), proxyClient, &itemsRecovered, acc, opts))
	require.Len(t, itemsRecovered, 2)
	require.True(t, isConditionProtected(itemsRecovered[0].ObjectReferenceStatusCondition) || itemsRecovered[0].Created, "authorization snapshot must survive alias deduplication")

	checkRecovered := &unstructured.Unstructured{}
	checkRecovered.SetGroupVersionKind(canonicalGVK)
	require.NoError(t, proxyClient.Get(ctx, client.ObjectKey{Namespace: "solar-prod", Name: "alias-widget"}, checkRecovered))
	var mgrs2 []string
	for _, mf := range checkRecovered.GetManagedFields() {
		mgrs2 = append(mgrs2, mf.Manager)
	}
	require.Contains(t, mgrs2, ownerNew0)
	require.Contains(t, mgrs2, ownerNew1)
	require.NotContains(t, mgrs2, ownerOld2, "restart recovery from aliased bridge must migrate -2 -> -1 without leaving untracked manager")
}

func TestClusterScopedGeneratorMigrationPairsByLogicalNamespaceInReversedOrder(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))

	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "example.io", Version: "v1"},
	})
	clusterGVK := schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "ClusterWidget"}
	mapper.Add(clusterGVK, k8smeta.RESTScopeRoot)

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithReturnManagedFields().
		Build()

	p := Processor{
		GatherClient:      baseClient,
		Mapper:            mapper,
		ReplicationOwners: ssa.NewReplicationOwnerResolver(baseClient, baseClient, mapper),
	}

	prefix := meta.ReplicationFieldOwnerPrefix("gtr-cluster-ns", "")
	makeClusterID := func(ns, origin string) gvk.ResourceID {
		return gvk.ResourceID{
			TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
				TenantResourceID: gvk.TenantResourceID{Tenant: "solar"},
				Origin:           origin,
			},
			Group:     "example.io",
			Version:   "v1",
			Kind:      "ClusterWidget",
			Namespace: ns,
			Name:      "shared-cluster-widget",
		}
	}
	makeClusterObj := func(data map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "example.io/v1",
			"kind":       "ClusterWidget",
			"metadata":   map[string]any{"name": "shared-cluster-widget"},
			"data":       data,
		}}
	}

	idAOld := makeClusterID("ns-alpha", "0/generator-0-1")
	idBOld := makeClusterID("ns-beta", "0/generator-0-1")
	idANew := makeClusterID("ns-alpha", "0/generator-0-0")
	idBNew := makeClusterID("ns-beta", "0/generator-0-0")

	ownerAOld := prefix + "/" + idAOld.FieldOwner("")
	ownerBOld := prefix + "/" + idBOld.FieldOwner("")
	ownerANew := prefix + "/" + idANew.FieldOwner("")
	ownerBNew := prefix + "/" + idBNew.FieldOwner("")

	// Seed live cluster-scoped object where ns-alpha owns key "alpha" and ns-beta owns key "beta".
	require.NoError(t, baseClient.Patch(ctx, makeClusterObj(map[string]any{"alpha": "v1"}), client.Apply, client.FieldOwner(ownerAOld)))
	require.NoError(t, baseClient.Patch(ctx, makeClusterObj(map[string]any{"beta": "v1"}), client.Apply, client.FieldOwner(ownerBOld)))

	var patchCount int
	countingClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() == types.JSONPatchType {
				patchCount++
			}

			return underlying.Patch(ctx, obj, patch, opts...)
		},
	})

	now := metav1.Now()
	acc := Accumulator{}
	// Populate accumulator with distinct per-namespace fields; Force=false will fail with
	// an SSA ownership conflict if ns-alpha's old manager is cross-paired with ns-beta's new manager!
	AccumulatorAdd(acc, idBNew, AccumulatorObject{
		Origin: idBNew.TenantResourceIDWithOrigin,
		Object: makeClusterObj(map[string]any{"beta": "v2"}),
	})
	AccumulatorAdd(acc, idANew, AccumulatorObject{
		Origin: idANew.TenantResourceIDWithOrigin,
		Object: makeClusterObj(map[string]any{"alpha": "v2"}),
	})

	// Exercise both processed slice orders (A then B, and B then A) so that regardless
	// of Go map iteration order in acc, at least one run observes reversed namespace order.
	for _, reverseProcessed := range []bool{false, true} {
		// Reset live managedFields to legacy owners before each sub-run.
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(clusterGVK)
		if err := baseClient.Get(ctx, client.ObjectKey{Name: "shared-cluster-widget"}, existing); err == nil {
			require.NoError(t, baseClient.Delete(ctx, existing))
		}
		require.NoError(t, baseClient.Patch(ctx, makeClusterObj(map[string]any{"alpha": "v1"}), client.Apply, client.FieldOwner(ownerAOld)))
		require.NoError(t, baseClient.Patch(ctx, makeClusterObj(map[string]any{"beta": "v1"}), client.Apply, client.FieldOwner(ownerBOld)))

		entryA := meta.ObjectReferenceStatus{
			ResourceID:    idAOld,
			ClusterScoped: true,
			Type:          meta.ReadyCondition,
			Status:        metav1.ConditionTrue,
			Created:       true,
			LastApply:     now,
		}
		entryB := meta.ObjectReferenceStatus{
			ResourceID:    idBOld,
			ClusterScoped: true,
			Type:          meta.ReadyCondition,
			Status:        metav1.ConditionTrue,
			Created:       false,
			LastApply:     now,
		}

		var items meta.ProcessedItems
		if reverseProcessed {
			items = meta.ProcessedItems{entryB, entryA}
		} else {
			items = meta.ProcessedItems{entryA, entryB}
		}

		persisted := append(meta.ProcessedItems(nil), items...)
		patchCount = 0
		opts := ProcessorOptions{
			FieldOwnerPrefix: prefix,
			Prune:            true,
			Force:            false,
			PublishStatus: func(_ context.Context, bridge meta.ProcessedItems) error {
				persisted = append(meta.ProcessedItems(nil), bridge...)

				return nil
			},
			ReadStatus: func(_ context.Context) (meta.ProcessedItems, error) {
				return append(meta.ProcessedItems(nil), persisted...), nil
			},
		}

		require.NoError(t, p.Reconcile(ctx, logr.Discard(), countingClient, &items, acc, opts))
		require.Equal(t, 1, patchCount, "physical-target JSONPatch batching must combine both namespace renames into 1 PATCH")
		require.Len(t, items, 2)

		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(clusterGVK)
		require.NoError(t, baseClient.Get(ctx, client.ObjectKey{Name: "shared-cluster-widget"}, live))
		dataMap, _, err := unstructured.NestedStringMap(live.Object, "data")
		require.NoError(t, err)
		require.Equal(t, map[string]string{"alpha": "v2", "beta": "v2"}, dataMap)

		ownerFields := make(map[string]string)
		for _, mf := range live.GetManagedFields() {
			if mf.FieldsV1 != nil {
				ownerFields[mf.Manager] = string(mf.FieldsV1.Raw)
			}
		}
		require.Contains(t, ownerFields[ownerANew], "alpha", "ns-alpha manager must retain ownership of alpha")
		require.NotContains(t, ownerFields[ownerANew], "beta", "ns-alpha manager must not steal beta ownership")
		require.Contains(t, ownerFields[ownerBNew], "beta", "ns-beta manager must retain ownership of beta")
		require.NotContains(t, ownerFields[ownerBNew], "alpha", "ns-beta manager must not steal alpha ownership")
	}
}

func BenchmarkMigrateGeneratorOriginsActive(b *testing.B) {
	for _, targetCount := range []int{10, 100} {
		b.Run(fmt.Sprintf("targets=%d", targetCount), func(b *testing.B) {
			p, _ := policyProcessor()
			prefix := "benchprefix"
			now := metav1.Now()

			baseProcessed := make(meta.ProcessedItems, 0, targetCount)
			acc := make(Accumulator, targetCount)
			liveFieldsByName := make(map[string][]metav1.ManagedFieldsEntry, targetCount)

			for i := range targetCount {
				name := fmt.Sprintf("cm-%03d", i)
				oldID := makeGenTestID("solar-prod", name, "solar", "0/generator-0-1")
				newID := makeGenTestID("solar-prod", name, "solar", "0/generator-0-0")
				oldOwner := prefix + "/" + oldID.FieldOwner("")

				baseProcessed = append(baseProcessed, meta.ObjectReferenceStatus{
					ResourceID: oldID,
					ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
						Type:      meta.ReadyCondition,
						Status:    metav1.ConditionTrue,
						Created:   true,
						LastApply: now,
					},
				})
				AccumulatorAdd(acc, newID, AccumulatorObject{
					Origin: newID.TenantResourceIDWithOrigin,
					Object: makeGenTestConfigMap("solar-prod", name, map[string]any{"k": "v"}),
				})
				liveFieldsByName[name] = []metav1.ManagedFieldsEntry{
					{Manager: oldOwner, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1"},
				}
			}

			persisted := make(meta.ProcessedItems, len(baseProcessed))
			benchClient := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					u := obj.(*unstructured.Unstructured)
					u.SetResourceVersion("1")
					u.SetManagedFields(append([]metav1.ManagedFieldsEntry(nil), liveFieldsByName[key.Name]...))

					return nil
				},
				Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
					return nil
				},
			})

			opts := ProcessorOptions{
				FieldOwnerPrefix: prefix,
				PublishStatus: func(_ context.Context, bridge meta.ProcessedItems) error {
					persisted = bridge

					return nil
				},
				ReadStatus: func(_ context.Context) (meta.ProcessedItems, error) {
					return persisted, nil
				},
			}

			work := make(meta.ProcessedItems, len(baseProcessed))
			b.ReportAllocs()
			b.ResetTimer()

			for b.Loop() {
				copy(work, baseProcessed)
				persisted = baseProcessed
				if errs := p.migrateGeneratorOrigins(b.Context(), benchClient, &work, acc, opts); errs != 0 {
					b.Fatalf("unexpected errors: %d", errs)
				}
			}
		})
	}
}
