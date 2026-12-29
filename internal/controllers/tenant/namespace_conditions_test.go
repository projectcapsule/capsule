// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/metrics"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	namespaceindex "github.com/projectcapsule/capsule/pkg/runtime/indexers/namespace"
)

// namespaceConditionFixture serves Namespace status as a subresource, like the
// API server, and counts the Namespace status patches the controller sends.
func namespaceConditionFixture(t testing.TB, funcs interceptor.Funcs, objects ...client.Object) (*Manager, client.WithWatch, *atomic.Int64) {
	t.Helper()

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, networkingv1.AddToScheme, rbacv1.AddToScheme, capsulev1beta2.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	patches := &atomic.Int64{}
	patch := funcs.SubResourcePatch
	funcs.SubResourcePatch = func(ctx context.Context, c client.Client, subResource string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
		if _, ok := obj.(*corev1.Namespace); ok && subResource == "status" {
			patches.Add(1)
		}

		if patch != nil {
			return patch(ctx, c, subResource, obj, p, opts...)
		}

		return c.SubResource(subResource).Patch(ctx, obj, p, opts...)
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&capsulev1beta2.Tenant{}, &corev1.Namespace{}).
		WithIndex(&corev1.Namespace{}, namespaceindex.OwnerReferenceIndex, func(obj client.Object) []string {
			for _, ref := range obj.GetOwnerReferences() {
				if ref.Kind == "Tenant" {
					return []string{ref.Name}
				}
			}

			return nil
		}).
		WithInterceptorFuncs(funcs).
		Build()

	discovery := &benchmarkDiscovery{FakeDiscovery: &discoveryfake.FakeDiscovery{Fake: &ktesting.Fake{}}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{{Group: "example.com", Version: "v1", Resource: "widgets"}: "WidgetList"})

	return &Manager{Client: cl, reader: cl, DynamicClient: dyn, DiscoveryClient: discovery, Metrics: metrics.NewTenantRecorder(), Configuration: cleanupTestConfiguration{}, Log: logr.Discard()}, cl, patches
}

func namespaceCondition(t testing.TB, c client.Client, name string, conditionType corev1.NamespaceConditionType) *corev1.NamespaceCondition {
	t.Helper()

	ns := &corev1.Namespace{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: name}, ns); err != nil {
		t.Fatalf("get namespace %q: %v", name, err)
	}

	for i := range ns.Status.Conditions {
		if ns.Status.Conditions[i].Type == conditionType {
			return &ns.Status.Conditions[i]
		}
	}

	return nil
}

func expectNamespaceCordoned(t testing.TB, c client.Client, name string, cordoned bool) *corev1.NamespaceCondition {
	t.Helper()

	got := namespaceCondition(t, c, name, meta.NamespaceCordonedCondition)
	if got == nil {
		t.Fatalf("namespace %q has no %s condition", name, meta.NamespaceCordonedCondition)
	}

	want := meta.NewNamespaceCordonedCondition(cordoned)
	if got.Status != want.Status || got.Reason != want.Reason || got.Message != want.Message {
		t.Fatalf("namespace %q %s = %s/%s/%q, want %s/%s/%q", name, got.Type, got.Status, got.Reason, got.Message, want.Status, want.Reason, want.Message)
	}

	if got.LastTransitionTime.IsZero() {
		t.Fatalf("namespace %q %s has no lastTransitionTime", name, got.Type)
	}

	return got
}

func cordon(ns *corev1.Namespace) *corev1.Namespace {
	ns.Labels[meta.CordonedLabel] = meta.ValueTrue

	return ns
}

// The Tenant queue reports each owned namespace's cordoning on the Namespace
// itself, from the same label admission selects on, and leaves terminating
// namespaces, other Tenants and other conditions, readiness included, alone.
func TestTenantReconcilePublishesNamespaceCordonedCondition(t *testing.T) {
	a := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid"}
	b := &capsulev1beta2.Tenant{Name: "tenant-b", UID: "tenant-b-uid"}
	past := metav1.NewTime(time.Unix(0, 0).UTC())
	native := corev1.NamespaceCondition{Type: corev1.NamespaceDeletionContentFailure, Status: corev1.ConditionFalse, Reason: "ContentDeleted", Message: "All content successfully deleted", LastTransitionTime: past}
	foreign := corev1.NamespaceCondition{Type: "example.com/Probe", Status: corev1.ConditionTrue, Reason: "Probed", LastTransitionTime: past}
	readiness := corev1.NamespaceCondition{Type: meta.NamespaceConditionPrefix + "Readiness-configuration", Status: corev1.ConditionTrue, Reason: "Ready", Message: "configuration is ready", LastTransitionTime: past}

	plain := cleanupOwnedNamespace(a, "plain", false)
	plain.Status.Conditions = []corev1.NamespaceCondition{native, foreign, readiness}
	cordoned := cordon(cleanupOwnedNamespace(a, "cordoned", false))
	terminating := cordon(cleanupOwnedNamespace(a, "terminating", true))
	other := cordon(cleanupOwnedNamespace(b, "other", false))

	manager, cl, patches := namespaceConditionFixture(t, interceptor.Funcs{}, a, b, plain, cordoned, terminating, other)

	if err := manager.reconcileActiveTenantNamespaces(t.Context(), logr.Discard(), a); err != nil {
		t.Fatalf("reconcile Tenant namespaces: %v", err)
	}

	expectNamespaceCordoned(t, cl, plain.Name, false)
	expectNamespaceCordoned(t, cl, cordoned.Name, true)

	for _, name := range []string{terminating.Name, other.Name} {
		if got := namespaceCondition(t, cl, name, meta.NamespaceCordonedCondition); got != nil {
			t.Errorf("namespace %q %s = %+v, want no condition", name, got.Type, got)
		}
	}

	for _, want := range []corev1.NamespaceCondition{native, foreign, readiness} {
		got := namespaceCondition(t, cl, plain.Name, want.Type)
		if got == nil || got.Status != want.Status || got.Reason != want.Reason || got.Message != want.Message || !got.LastTransitionTime.Equal(&want.LastTransitionTime) {
			t.Errorf("namespace %q %s = %+v, want %+v", plain.Name, want.Type, got, want)
		}
	}

	if got := patches.Load(); got != 2 {
		t.Errorf("namespace status patches = %d, want 2", got)
	}

	// The Tenant keeps its per-namespace copy until a deprecation plan retires it.
	for name, want := range map[string]metav1.ConditionStatus{plain.Name: metav1.ConditionFalse, cordoned.Name: metav1.ConditionTrue} {
		item := a.Status.GetInstance(&capsulev1beta2.TenantStatusNamespaceItem{Name: name})
		if item == nil {
			t.Fatalf("Tenant status has no entry for %q", name)
		}

		if got := item.Conditions.GetConditionByType(meta.CordonedCondition); got == nil || got.Status != want {
			t.Errorf("Tenant status %q Cordoned = %+v, want %s", name, got, want)
		}
	}

	patches.Store(0)

	if err := manager.reconcileActiveTenantNamespaces(t.Context(), logr.Discard(), a); err != nil {
		t.Fatalf("reconcile unchanged Tenant namespaces: %v", err)
	}

	if got := patches.Load(); got != 0 {
		t.Errorf("unchanged reconcile sent %d namespace status patches, want none", got)
	}
}

// Cordoning by a namespace owner or for the whole Tenant moves only the
// affected namespaces, and lastTransitionTime only moves with the status.
func TestTenantReconcileFollowsNamespaceAndTenantCordoning(t *testing.T) {
	a := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid"}
	b := &capsulev1beta2.Tenant{Name: "tenant-b", UID: "tenant-b-uid"}
	past := metav1.NewTime(time.Unix(0, 0).UTC())
	active := meta.NewNamespaceCordonedCondition(false)
	active.LastTransitionTime = past

	first := cleanupOwnedNamespace(a, "first", false)
	second := cleanupOwnedNamespace(a, "second", false)
	other := cleanupOwnedNamespace(b, "other", false)
	for _, ns := range []*corev1.Namespace{first, second, other} {
		ns.Status.Conditions = []corev1.NamespaceCondition{active}
	}

	manager, cl, patches := namespaceConditionFixture(t, interceptor.Funcs{}, a, b, first, second, other)

	if err := manager.reconcileActiveTenantNamespaces(t.Context(), logr.Discard(), a); err != nil {
		t.Fatalf("reconcile Tenant namespaces: %v", err)
	}

	if got := patches.Load(); got != 0 {
		t.Fatalf("namespace status patches for unchanged conditions = %d, want none", got)
	}

	current := &corev1.Namespace{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(first), current); err != nil {
		t.Fatal(err)
	}

	if err := cl.Update(t.Context(), cordon(current)); err != nil {
		t.Fatalf("cordon %q: %v", first.Name, err)
	}

	if err := manager.reconcileActiveTenantNamespaces(t.Context(), logr.Discard(), a); err != nil {
		t.Fatalf("reconcile after namespace cordon: %v", err)
	}

	if got := expectNamespaceCordoned(t, cl, first.Name, true); !got.LastTransitionTime.After(past.Time) {
		t.Errorf("namespace %q lastTransitionTime = %v, want it to move with the status", first.Name, got.LastTransitionTime)
	}

	if got := expectNamespaceCordoned(t, cl, second.Name, false); !got.LastTransitionTime.Equal(&past) {
		t.Errorf("namespace %q lastTransitionTime = %v, want %v", second.Name, got.LastTransitionTime, past)
	}

	if got := patches.Load(); got != 1 {
		t.Errorf("namespace status patches after cordoning one namespace = %d, want 1", got)
	}

	tenant := &capsulev1beta2.Tenant{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(a), tenant); err != nil {
		t.Fatal(err)
	}

	tenant.Status = a.Status
	tenant.Spec.Cordoned = true

	if err := manager.reconcileActiveTenantNamespaces(t.Context(), logr.Discard(), tenant); err != nil {
		t.Fatalf("reconcile cordoned Tenant: %v", err)
	}

	expectNamespaceCordoned(t, cl, first.Name, true)
	expectNamespaceCordoned(t, cl, second.Name, true)

	if got := expectNamespaceCordoned(t, cl, other.Name, false); !got.LastTransitionTime.Equal(&past) {
		t.Errorf("namespace %q of another Tenant changed: %+v", other.Name, got)
	}
}

// Another status writer between our read and our patch must not lose its
// condition, and the retry must use the namespace as it is now.
func TestNamespaceCordonedConditionRetriesConflictsFromAFreshRead(t *testing.T) {
	a := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid"}
	ns := cleanupOwnedNamespace(a, "contended", false)
	foreign := corev1.NamespaceCondition{Type: "example.com/Probe", Status: corev1.ConditionTrue, Reason: "Probed", LastTransitionTime: metav1.NewTime(time.Unix(0, 0).UTC())}

	var raced atomic.Bool

	manager, cl, patches := namespaceConditionFixture(t, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*corev1.Namespace); ok && raced.CompareAndSwap(false, true) {
				current := &corev1.Namespace{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
					return err
				}

				current.Status.Conditions = append(current.Status.Conditions, foreign)
				if err := c.Status().Update(ctx, current); err != nil {
					return err
				}

				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
					return err
				}

				if err := c.Update(ctx, cordon(current)); err != nil {
					return err
				}
			}

			return c.SubResource(subResource).Patch(ctx, obj, p, opts...)
		},
	}, a, ns)

	if err := manager.reconcileActiveTenantNamespaces(t.Context(), logr.Discard(), a); err != nil {
		t.Fatalf("reconcile Tenant namespaces: %v", err)
	}

	expectNamespaceCordoned(t, cl, ns.Name, true)

	if got := namespaceCondition(t, cl, ns.Name, foreign.Type); got == nil || got.Status != foreign.Status || got.Reason != foreign.Reason {
		t.Errorf("concurrent writer's condition = %+v, want %+v", got, foreign)
	}

	if got := patches.Load(); got != 2 {
		t.Errorf("namespace status patches = %d, want a conflict and one retry", got)
	}
}

// A namespace recreated under the same name while we retry is not the one we
// reconciled, so it must not inherit a condition computed for the old one.
func TestNamespaceCordonedConditionSkipsARecreatedNamespace(t *testing.T) {
	a := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid"}
	ns := cleanupOwnedNamespace(a, "recreated", false)

	var raced atomic.Bool

	manager, cl, patches := namespaceConditionFixture(t, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*corev1.Namespace); ok && raced.CompareAndSwap(false, true) {
				if err := c.Delete(ctx, obj); err != nil {
					return err
				}

				replacement := cleanupOwnedNamespace(a, obj.GetName(), false)
				replacement.UID = "replacement-uid"
				if err := c.Create(ctx, replacement); err != nil {
					return err
				}

				return apierrors.NewConflict(schema.GroupResource{Resource: "namespaces"}, obj.GetName(), errors.New("recreated"))
			}

			return c.SubResource(subResource).Patch(ctx, obj, p, opts...)
		},
	}, a, ns)

	if err := manager.reconcileActiveTenantNamespaces(t.Context(), logr.Discard(), a); err != nil {
		t.Fatalf("reconcile Tenant namespaces: %v", err)
	}

	if got := namespaceCondition(t, cl, ns.Name, meta.NamespaceCordonedCondition); got != nil {
		t.Errorf("recreated namespace %s = %+v, want no condition", got.Type, got)
	}

	if got := patches.Load(); got != 1 {
		t.Errorf("namespace status patches = %d, want only the conflicting one", got)
	}
}

// When the API server rejects the namespace metadata, the namespace keeps its
// previous labels, so the condition must not report the rejected cordon.
func TestNamespaceCordonedConditionWaitsForAcceptedMetadata(t *testing.T) {
	a := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid", Spec: capsulev1beta2.TenantSpec{Cordoned: true}}
	ns := cleanupOwnedNamespace(a, "rejected", false)

	manager, cl, patches := namespaceConditionFixture(t, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, obj.GetName(), errors.New("denied by an admission webhook"))
			}

			return c.Update(ctx, obj, opts...)
		},
	}, a, ns)

	if err := manager.reconcileActiveTenantNamespaces(t.Context(), logr.Discard(), a); err == nil {
		t.Fatal("reconcile with rejected namespace metadata succeeded, want the rejection")
	}

	if got := namespaceCondition(t, cl, ns.Name, meta.NamespaceCordonedCondition); got != nil {
		t.Errorf("namespace %s = %+v, want no condition while its metadata is rejected", got.Type, got)
	}

	if got := patches.Load(); got != 0 {
		t.Errorf("namespace status patches = %d, want none", got)
	}
}

// A namespace moved to another Tenant is reported by its new Tenant, from the
// label admission still enforces, and the old Tenant stops writing it.
func TestNamespaceCordonedConditionFollowsAnOwnershipChange(t *testing.T) {
	a := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid", Spec: capsulev1beta2.TenantSpec{Cordoned: true}}
	b := &capsulev1beta2.Tenant{Name: "tenant-b", UID: "tenant-b-uid"}
	ns := cleanupOwnedNamespace(a, "moved", false)

	manager, cl, patches := namespaceConditionFixture(t, interceptor.Funcs{}, a, b, ns)

	// The full namespace pass, so the old Tenant also collects its RuleStatus
	// from namespaces it no longer owns.
	reconcile := func(tnt *capsulev1beta2.Tenant) {
		t.Helper()

		if err := manager.reconcileNamespaces(t.Context(), logr.Discard(), tnt); err != nil {
			t.Fatalf("reconcile %s: %v", tnt.Name, err)
		}
	}

	reconcile(a)
	expectNamespaceCordoned(t, cl, ns.Name, true)

	// What an administrator's move leaves on the namespace.
	moved := &corev1.Namespace{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(ns), moved); err != nil {
		t.Fatal(err)
	}

	moved.Labels[meta.TenantLabel] = b.Name
	moved.OwnerReferences = cleanupOwnedNamespace(b, moved.Name, false).OwnerReferences

	if err := cl.Update(t.Context(), moved); err != nil {
		t.Fatalf("move %q to %s: %v", moved.Name, b.Name, err)
	}

	patches.Store(0)

	// Tenant B never managed the cordon label, so the namespace keeps it and
	// admission keeps enforcing it. The condition reports that.
	reconcile(a)
	reconcile(b)
	expectNamespaceCordoned(t, cl, ns.Name, true)

	// From then on B's cordoning decides, and A's no longer reaches it.
	b.Spec.Cordoned = true
	reconcile(b)

	b.Spec.Cordoned = false
	reconcile(b)
	reconcile(a)

	expectNamespaceCordoned(t, cl, ns.Name, false)

	if got := patches.Load(); got != 1 {
		t.Errorf("namespace status patches after the move = %d, want 1 for B's uncordon", got)
	}
}

// Unchanged namespaces must cost no status write, and a Tenant-wide cordon
// change one write per namespace of that Tenant. Other Tenants' namespaces
// stay in the owner index.
func BenchmarkTenantNamespaceConditions(b *testing.B) {
	for _, tenants := range []int{1, 8} {
		for _, namespaces := range []int{16, 128, 512} {
			for _, mode := range []string{"unchanged", "cordon-toggle"} {
				b.Run(fmt.Sprintf("tenants=%d/namespaces=%d/%s", tenants, namespaces, mode), func(b *testing.B) {
					objects := make([]client.Object, 0, tenants*(namespaces+1))
					for i := range tenants {
						tnt := &capsulev1beta2.Tenant{Name: fmt.Sprintf("tenant-%d", i), UID: types.UID(fmt.Sprintf("tenant-%d-uid", i))}
						objects = append(objects, tnt)

						for n := range namespaces {
							objects = append(objects, cleanupOwnedNamespace(tnt, fmt.Sprintf("tenant-%d-ns-%d", i, n), false))
						}
					}

					manager, cl, patches := namespaceConditionFixture(b, interceptor.Funcs{}, objects...)

					target := &capsulev1beta2.Tenant{}
					if err := cl.Get(b.Context(), client.ObjectKey{Name: "tenant-0"}, target); err != nil {
						b.Fatal(err)
					}

					// Publish once, so "unchanged" measures the steady state.
					if err := manager.reconcileActiveTenantNamespaces(b.Context(), logr.Discard(), target); err != nil {
						b.Fatal(err)
					}

					patches.Store(0)
					b.ReportAllocs()

					for b.Loop() {
						if mode == "cordon-toggle" {
							target.Spec.Cordoned = !target.Spec.Cordoned
						}

						if err := manager.reconcileActiveTenantNamespaces(b.Context(), logr.Discard(), target); err != nil {
							b.Fatal(err)
						}
					}

					if len(target.Status.Spaces) != namespaces {
						b.Fatalf("Tenant status has %d namespaces, want %d", len(target.Status.Spaces), namespaces)
					}

					expectNamespaceCordoned(b, cl, "tenant-0-ns-0", target.Spec.Cordoned)

					want := 0
					if mode == "cordon-toggle" {
						want = namespaces
					}

					if got := patches.Load(); got != int64(want*b.N) {
						b.Fatalf("namespace status patches = %d over %d runs, want %d per run", got, b.N, want)
					}

					b.ReportMetric(float64(patches.Load())/float64(b.N), "status-patches/op")
				})
			}
		}
	}
}
