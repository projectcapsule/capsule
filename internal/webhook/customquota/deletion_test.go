// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package customquota

import (
	"context"
	"fmt"
	"strings"
	"testing"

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
