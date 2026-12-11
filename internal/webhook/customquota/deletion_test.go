// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package customquota

import (
	"context"
	"fmt"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	mockclient "github.com/projectcapsule/capsule/internal/mocks/client"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/quota"
)

func quotaAdmissionObject(global, terminating, ready bool, limit string) client.Object {
	status := capsulev1beta2.CustomQuotaStatus{
		ObservedGeneration: 1,
		Conditions:         meta.ConditionList{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue}},
	}
	if !ready {
		status.ObservedGeneration = 0
	}
	spec := capsulev1beta2.CustomQuotaSpec{
		Limit:   resource.MustParse(limit),
		Sources: []capsulev1beta2.CustomQuotaSpecSource{{APIVersion: "v1", Kind: "Pod", Operation: quota.OpCount}},
	}
	var obj client.Object = &capsulev1beta2.CustomQuota{Name: "pods", Namespace: "tenant-a", Generation: 1, Spec: spec, Status: status}
	if global {
		obj = &capsulev1beta2.GlobalCustomQuota{
			Name: "pods", Generation: 1,
			Spec:   capsulev1beta2.GlobalCustomQuotaSpec{CustomQuotaSpec: spec},
			Status: capsulev1beta2.GlobalCustomQuotaStatus{CustomQuotaStatus: status, Namespaces: []string{"tenant-a"}},
		}
	}
	if terminating {
		now := metav1.Now()
		obj.SetDeletionTimestamp(&now)
		obj.SetFinalizers([]string{"test.projectcapsule.dev/hold"})
	}
	return obj
}

func quotaAdmissionFixture(t testing.TB, objects []client.Object, hooks interceptor.Funcs) (*objectCalculationHandler, client.Client, admission.Request) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := capsulev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&capsulev1beta2.QuantityLedger{}).WithInterceptorFuncs(hooks).Build()
	h := &objectCalculationHandler{targetsCache: cache.NewCompiledTargetsCache[string](), jsonPathCache: cache.NewJSONPathCache()}
	req := admission.Request{
		UID: "create-pod", Namespace: "tenant-a", Name: "pod", Kind: metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
		Object: runtime.RawExtension{Object: &corev1.Pod{Name: "pod", Namespace: "tenant-a"}},
	}
	return h, c, req
}

func TestCreateSkipsTerminatingCustomQuotas(t *testing.T) {
	for _, global := range []bool{false, true} {
		for _, ready := range []bool{false, true} {
			for _, liveQuota := range []bool{false, true} {
				t.Run(fmt.Sprintf("global=%t/ready=%t/liveQuota=%t", global, ready, liveQuota), func(t *testing.T) {
					// The terminating quota has no ledger, as after foreground GC.
					objects := []client.Object{quotaAdmissionObject(global, true, ready, "0")}
					if liveQuota {
						active := quotaAdmissionObject(global, false, true, "0")
						active.SetName("live")
						namespace := "tenant-a"
						if global {
							namespace = configuration.ControllerNamespace()
						}
						objects = append(objects, active, ledgerForTest(client.ObjectKey{Namespace: namespace, Name: "live"}, "0"))
					}
					gets := 0
					h, c, req := quotaAdmissionFixture(t, objects, interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							gets++
							return c.Get(ctx, key, obj, opts...)
						},
					})
					resp := h.OnCreate(c, c, nil, nil)(t.Context(), req)
					if liveQuota {
						if resp == nil || resp.Allowed || !strings.Contains(resp.Result.Message, `"live"`) || !strings.Contains(resp.Result.Message, "exceeds limit") {
							t.Fatalf("live quota must still deny the create: %#v", resp)
						}
					} else {
						if resp != nil {
							t.Fatalf("terminating quota must not block the create: %#v", resp)
						}
						if gets != 0 || h.targetsCache.Stats() != 0 {
							t.Fatalf("terminating quota performed work: %d GETs, %d compiled targets", gets, h.targetsCache.Stats())
						}
					}
				})
			}
		}
	}
}

func BenchmarkCustomQuotaAdmissionLifecycle(b *testing.B) {
	for _, global := range []bool{false, true} {
		for _, tenants := range []int{1, 1000} {
			for _, state := range []string{"allow", "deny", "terminating"} {
				b.Run(fmt.Sprintf("global=%t/tenants=%d/%s", global, tenants, state), func(b *testing.B) {
					limit := "0"
					if state == "allow" {
						limit = "2"
					}
					objects := []client.Object{quotaAdmissionObject(global, state == "terminating", true, limit)}
					if state != "terminating" {
						namespace := "tenant-a"
						if global {
							namespace = configuration.ControllerNamespace()
						}
						objects = append(objects, ledgerForTest(client.ObjectKey{Namespace: namespace, Name: "pods"}, "0"))
					}
					for i := range tenants {
						objects = append(objects, &capsulev1beta2.Tenant{Name: fmt.Sprintf("tenant-%d", i)})
					}
					calls := &mockclient.CallCounter{}
					h, c, req := quotaAdmissionFixture(b, objects, calls.Interceptors())
					req.DryRun = new(true)
					call := h.OnCreate(c, c, nil, nil)
					call(b.Context(), req)
					calls.Reset()
					b.ReportAllocs()
					for b.Loop() {
						call(b.Context(), req)
					}
					calls.Report(b)
				})
			}
		}
	}
}

func claimedQuotaAdmissionObject(global, terminating bool) client.Object {
	obj := quotaAdmissionObject(global, terminating, true, "2")
	claims := []capsulev1beta2.CustomQuotaClaimItem{{Name: "pod", Namespace: "tenant-a", UID: "pod-uid", Usage: resource.MustParse("1")}}
	switch q := obj.(type) {
	case *capsulev1beta2.CustomQuota:
		q.Status.Claims = claims
	case *capsulev1beta2.GlobalCustomQuota:
		q.Status.Claims = claims
	}
	return obj
}

func TestDeleteHonorsCustomQuotaLifecycle(t *testing.T) {
	for _, global := range []bool{false, true} {
		for _, terminating := range []bool{false, true} {
			for _, ledgerExists := range []bool{false, true} {
				t.Run(fmt.Sprintf("global=%t/terminating=%t/ledgerExists=%t", global, terminating, ledgerExists), func(t *testing.T) {
					obj := claimedQuotaAdmissionObject(global, terminating)
					ledgerKey := client.ObjectKey{Namespace: "tenant-a", Name: obj.GetName()}
					liveNamespace := configuration.ControllerNamespace()
					if global {
						ledgerKey.Namespace, liveNamespace = liveNamespace, ledgerKey.Namespace
					}
					// A live quota in the other DELETE loop must still be processed.
					live := claimedQuotaAdmissionObject(!global, false)
					live.SetName("live")
					liveKey := client.ObjectKey{Namespace: liveNamespace, Name: "live"}
					objects := []client.Object{&corev1.Namespace{Name: "tenant-a"}, obj, live, ledgerForTest(liveKey, "1")}
					if ledgerExists {
						objects = append(objects, ledgerForTest(ledgerKey, "1"))
					}
					ledgerGets := 0
					h, c, req := quotaAdmissionFixture(t, objects, interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if key == ledgerKey {
								if _, ok := obj.(*capsulev1beta2.QuantityLedger); ok {
									ledgerGets++
								}
							}
							return c.Get(ctx, key, obj, opts...)
						},
					})
					req.Operation = admissionv1.Delete
					req.OldObject = runtime.RawExtension{Object: &corev1.Pod{Name: "pod", Namespace: "tenant-a", UID: "pod-uid"}}
					resp := h.OnDelete(c, c, nil, nil)(t.Context(), req)
					if !terminating && !ledgerExists {
						if resp == nil || resp.Allowed || !strings.Contains(resp.Result.Message, "quantityledgers") || !strings.Contains(resp.Result.Message, "not found") {
							t.Fatalf("missing live ledger must remain an error: %#v", resp)
						}
						return
					}
					if resp != nil {
						t.Fatalf("delete must be allowed: %#v", resp)
					}
					if terminating && ledgerGets != 0 {
						t.Fatalf("terminating quota read its ledger %d times", ledgerGets)
					}
					ledger := &capsulev1beta2.QuantityLedger{}
					if err := c.Get(t.Context(), liveKey, ledger); err != nil {
						t.Fatal(err)
					}
					if len(ledger.Status.PendingDeletes) != 1 || ledger.Status.PendingDeletes[0].ObjectRef.UID != "pod-uid" {
						t.Fatalf("live quota did not record the claimed pod deletion: %#v", ledger.Status.PendingDeletes)
					}
					if ledgerExists {
						if err := c.Get(t.Context(), ledgerKey, ledger); err != nil {
							t.Fatal(err)
						}
						want := 1
						if terminating {
							want = 0
						}
						if len(ledger.Status.PendingDeletes) != want {
							t.Fatalf("pending deletes = %d, want %d", len(ledger.Status.PendingDeletes), want)
						}
					}
				})
			}
		}
	}
}

func BenchmarkCustomQuotaDeleteLifecycle(b *testing.B) {
	for _, global := range []bool{false, true} {
		for _, tenants := range []int{1, 1000} {
			for _, state := range []string{"live", "terminating", "missing-live"} {
				b.Run(fmt.Sprintf("global=%t/tenants=%d/%s", global, tenants, state), func(b *testing.B) {
					obj := claimedQuotaAdmissionObject(global, state == "terminating")
					objects := []client.Object{&corev1.Namespace{Name: "tenant-a"}, obj}
					if state == "live" {
						namespace := "tenant-a"
						if global {
							namespace = configuration.ControllerNamespace()
						}
						objects = append(objects, ledgerForTest(client.ObjectKey{Namespace: namespace, Name: "pods"}, "1"))
					}
					for i := range tenants {
						objects = append(objects, &capsulev1beta2.Tenant{Name: fmt.Sprintf("tenant-%d", i)})
					}
					calls := &mockclient.CallCounter{}
					h, c, req := quotaAdmissionFixture(b, objects, calls.Interceptors())
					req.Operation = admissionv1.Delete
					req.OldObject = runtime.RawExtension{Object: &corev1.Pod{Name: "pod", Namespace: "tenant-a", UID: "pod-uid"}}
					call := h.OnDelete(c, c, nil, nil)
					call(b.Context(), req)
					calls.Reset()
					b.ReportAllocs()
					for b.Loop() {
						call(b.Context(), req)
					}
					calls.Report(b)
				})
			}
		}
	}
}
