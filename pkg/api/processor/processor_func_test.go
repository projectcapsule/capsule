// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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
