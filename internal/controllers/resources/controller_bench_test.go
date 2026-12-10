// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package resources

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/internal/metrics"
	mockclient "github.com/projectcapsule/capsule/internal/mocks/client"
	"github.com/projectcapsule/capsule/pkg/api"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/processor"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/ssa"
)

type replicationBenchmarkClient struct{ client.WithWatch }

func BenchmarkControllerReplication(b *testing.B) {
	for _, kind := range []string{"global", "namespaced", "namespace-watcher"} {
		for _, count := range []int{1, 32} {
			b.Run(fmt.Sprintf("%s/steady/namespaces=%d", kind, count), func(b *testing.B) {
				scheme := runtime.NewScheme()
				for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, capsulev1beta2.AddToScheme} {
					if err := add(scheme); err != nil {
						b.Fatal(err)
					}
				}
				disabled, enabled := false, true
				common := func(name string) capsulev1beta2.TenantResourceCommonSpec {
					return capsulev1beta2.TenantResourceCommonSpec{
						Cordoned:        &disabled,
						Settings:        capsulev1beta2.TenantResourceCommonSpecSettings{Adopt: &disabled, Force: &disabled},
						PruningOnDelete: &enabled,
						ResyncPeriod:    metav1.Duration{Duration: time.Minute},
						Resources: []capsulev1beta2.ResourceSpec{
							{
								RawItems: []capsulev1beta2.RawExtension{
									{
										Raw: []byte(fmt.Sprintf("{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"metadata\":{\"name\":%q},\"data\":{\"tenant\":\"{{tenant.name}}\"}}", name)),
									},
								},
								Generators: []capsulev1beta2.TemplateItemSpec{
									{
										MissingKey: "zero",
										Template:   fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s-gen\ndata:\n  tenant: \"{{ $.tenant.metadata.name }}\"\n", name),
									},
								},
							},
						},
					}
				}
				global := &capsulev1beta2.GlobalTenantResource{
					Finalizers: []string{meta.ControllerFinalizer},
					APIVersion: capsulev1beta2.GroupVersion.String(),
					Kind:       "GlobalTenantResource",
					Name:       "global",
					UID:        "global-uid",
					Spec: capsulev1beta2.GlobalTenantResourceSpec{
						TenantResourceCommonSpec: common("global"),
						Scope:                    api.ResourceScopeNamespace,
						TenantSelector:           metav1.LabelSelector{MatchLabels: map[string]string{"selected": "true"}},
					},
				}
				local := &capsulev1beta2.TenantResource{
					Finalizers: []string{meta.ControllerFinalizer},
					APIVersion: capsulev1beta2.GroupVersion.String(),
					Kind:       "TenantResource",
					Name:       "local",
					Namespace:  "tenant-a-0",
					UID:        "local-uid",
					Spec:       capsulev1beta2.TenantResourceSpec{TenantResourceCommonSpec: common("local")},
				}
				cfg := &capsulev1beta2.CapsuleConfiguration{Name: "capsule"}
				objects := []client.Object{cfg, global, local}
				for _, name := range []string{"tenant-a", "tenant-b"} {
					tnt := &capsulev1beta2.Tenant{Name: name, UID: types.UID(name)}
					if name == "tenant-a" {
						tnt.Labels = map[string]string{"selected": "true"}
					}
					for i := range count {
						ns := fmt.Sprintf("%s-%d", name, i)
						tnt.Status.Namespaces = append(tnt.Status.Namespaces, ns)
						objects = append(objects, &corev1.Namespace{
							Name:            ns,
							Labels:          map[string]string{meta.TenantLabel: name},
							OwnerReferences: []metav1.OwnerReference{{APIVersion: capsulev1beta2.GroupVersion.String(), Kind: "Tenant", Name: name, UID: tnt.UID}},
						})
					}
					objects = append(objects, tnt)
				}
				mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
				mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), k8smeta.RESTScopeNamespace)
				calls := &mockclient.CallCounter{}
				hooks := calls.Interceptors()
				create := hooks.Create
				hooks.Create = func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
					object.SetUID(types.UID(object.GetNamespace() + "/" + object.GetName()))
					return create(ctx, c, object, opts...)
				}
				c := &replicationBenchmarkClient{fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objects...).WithStatusSubresource(global, local).WithReturnManagedFields().WithInterceptorFuncs(hooks).Build()}
				configuration := configuration.NewCapsuleConfiguration(b.Context(), c, c, nil, cfg.Name)
				proc := processor.Processor{Configuration: configuration, GatherClient: c, Mapper: mapper, AllowCrossNamespaceSelection: true}
				proc.Applied = cache.NewAppliedResources[ssa.ApplyCacheKey, ssa.ApplyResult](func(r ssa.ApplyResult) ssa.ApplyResult { r.LastApply = r.LastApply.DeepCopy(); return r })
				collector := NewCollector(c, mapper)
				globalClients := impersonatedClientLoader[*capsulev1beta2.GlobalTenantResource]{client: replicationClient{Client: c, reader: c}, configuration: configuration, resolve: globalServiceAccount}
				localClients := impersonatedClientLoader[*capsulev1beta2.TenantResource]{client: replicationClient{Client: c, reader: c}, configuration: configuration, resolve: namespacedServiceAccount}
				var r reconcile.Reconciler
				req := reconcile.Request{Name: global.Name}
				switch kind {
				case "global":
					r = &globalResourceController{
						client:        c,
						reader:        c,
						log:           logr.Discard(),
						configuration: configuration,
						processor:     proc,
						collector:     collector,
						clients:       globalClients,
						metrics:       metrics.NewGlobalTenantResourceRecorder(),
					}
				case "namespaced":
					r = &namespacedResourceController{
						client:        c,
						reader:        c,
						log:           logr.Discard(),
						configuration: configuration,
						processor:     proc,
						collector:     collector,
						clients:       localClients,
						metrics:       metrics.NewTenantResourceRecorder(),
					}
					req = reconcile.Request{NamespacedName: client.ObjectKeyFromObject(local)}
				case "namespace-watcher":
					r = &NamespaceTrigger{
						sources: testNamespaceSourceIndex(b, local), client: c, reader: c, log: logr.Discard(), configuration: configuration, processor: proc, collector: collector, globalClients: globalClients, namespacedClients: localClients,
						globalStatus: scopedStatusPatcher[*capsulev1beta2.GlobalTenantResource]{client: c, reader: c, factory: func() *capsulev1beta2.GlobalTenantResource { return &capsulev1beta2.GlobalTenantResource{} }, status: func(obj *capsulev1beta2.GlobalTenantResource) *capsulev1beta2.TenantResourceCommonStatus {
							return &obj.Status.TenantResourceCommonStatus
						}},
						namespacedStatus: scopedStatusPatcher[*capsulev1beta2.TenantResource]{client: c, reader: c, factory: func() *capsulev1beta2.TenantResource { return &capsulev1beta2.TenantResource{} }, status: func(obj *capsulev1beta2.TenantResource) *capsulev1beta2.TenantResourceCommonStatus {
							return &obj.Status.TenantResourceCommonStatus
						}},
					}
					req = reconcile.Request{Name: "tenant-a-0"}
				}
				if _, err := r.Reconcile(b.Context(), req); err != nil {
					b.Fatal(err)
				}
				verify := func() {
					b.Helper()
					switch kind {
					case "global":
						if err := c.Get(b.Context(), client.ObjectKeyFromObject(global), global); err != nil {
							b.Fatal(err)
						}
						if !meta.IsStatusConditionTrue(global.Status.Conditions, meta.ReadyCondition) {
							b.Fatalf("global replication failed: %#v", global.Status)
						}
					case "namespaced":
						if err := c.Get(b.Context(), client.ObjectKeyFromObject(local), local); err != nil {
							b.Fatal(err)
						}
						if !meta.IsStatusConditionTrue(local.Status.Conditions, meta.ReadyCondition) {
							b.Fatalf("namespaced replication failed: %#v", local.Status)
						}
					}
					maps := &corev1.ConfigMapList{}
					if err := c.List(b.Context(), maps); err != nil {
						b.Fatal(err)
					}
					want := count * 2
					if kind == "namespace-watcher" {
						want = 4
					}
					if len(maps.Items) != want {
						if err := c.Get(b.Context(), client.ObjectKeyFromObject(global), global); err != nil {
							b.Fatal(err)
						}
						if err := c.Get(b.Context(), client.ObjectKeyFromObject(local), local); err != nil {
							b.Fatal(err)
						}
						b.Fatalf("got %d replicated objects, want %d; global status=%+v local status=%+v", len(maps.Items), want, global.Status, local.Status)
					}
					for _, obj := range maps.Items {
						if obj.Data["tenant"] != "tenant-a" || !strings.HasPrefix(obj.Namespace, "tenant-a-") {
							b.Fatalf("incorrect tenant context: %s/%s: %v", obj.Namespace, obj.Name, obj.Data)
						}
					}
				}
				verify()
				calls.Reset()
				b.ReportAllocs()
				for b.Loop() {
					if _, err := r.Reconcile(b.Context(), req); err != nil {
						b.Fatal(err)
					}
				}
				calls.Report(b)
				verify()
			})
		}
	}
}

func BenchmarkPublishBridgeStatusProductionPath(b *testing.B) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, capsulev1beta2.AddToScheme} {
		if err := add(scheme); err != nil {
			b.Fatal(err)
		}
	}

	now := metav1.Now()

	for _, inventorySize := range []int{100, 500, 2000} {
		b.Run(fmt.Sprintf("inventory=%d", inventorySize), func(b *testing.B) {
			baseItems := make(meta.ProcessedItems, inventorySize)
			for i := range inventorySize {
				baseItems[i] = meta.ObjectReferenceStatus{
					ResourceID: gvk.NewResourceID(
						&unstructured.Unstructured{Object: map[string]any{
							"apiVersion": "v1",
							"kind":       "ConfigMap",
							"metadata": map[string]any{
								"namespace": fmt.Sprintf("tenant-a-%d", i%10),
								"name":      fmt.Sprintf("cm-%04d", i),
							},
						}},
						"tenant-a",
						"0/generator-0-0",
					),
					ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
						Type:      meta.ReadyCondition,
						Status:    metav1.ConditionTrue,
						Created:   true,
						LastApply: now,
					},
				}
			}

			concurrentExtra := meta.ObjectReferenceStatus{
				ResourceID: gvk.NewResourceID(
					&unstructured.Unstructured{Object: map[string]any{
						"apiVersion": "v1",
						"kind":       "ConfigMap",
						"metadata": map[string]any{
							"namespace": "tenant-a-concurrent",
							"name":      "cm-concurrent",
						},
					}},
					"tenant-a",
					"0/generator-0-0",
				),
				ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
					Type:      meta.ReadyCondition,
					Status:    metav1.ConditionTrue,
					Created:   true,
					LastApply: now,
				},
			}

			bridged := baseItems[0]
			bridged.Origin = "0/generator-0-1"
			bridgePayload := make(meta.ProcessedItems, 0, inventorySize+1)
			bridgePayload = append(bridgePayload, baseItems...)
			bridgePayload = append(bridgePayload, bridged)

			parent := &capsulev1beta2.GlobalTenantResource{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "global-bridge-bench",
					UID:        "global-bridge-bench-uid",
					Finalizers: []string{meta.ControllerFinalizer},
				},
			}
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(parent).
				WithStatusSubresource(parent).
				Build()

			statusOf := func(obj *capsulev1beta2.GlobalTenantResource) *capsulev1beta2.TenantResourceCommonStatus {
				return &obj.Status.TenantResourceCommonStatus
			}
			factory := func() *capsulev1beta2.GlobalTenantResource {
				return &capsulev1beta2.GlobalTenantResource{}
			}

			var checkpoint inventoryCheckpoint
			var opts processor.ProcessorOptions
			bindFullStatusCallbacks(&opts, c, c, parent, factory, statusOf, &checkpoint)

			b.ReportAllocs()
			b.ResetTimer()

			for b.Loop() {
				b.StopTimer()
				latest := &capsulev1beta2.GlobalTenantResource{}
				if err := c.Get(b.Context(), client.ObjectKeyFromObject(parent), latest); err != nil {
					b.Fatal(err)
				}
				latest.Status.ProcessedItems = make(meta.ProcessedItems, 0, inventorySize+1)
				latest.Status.ProcessedItems = append(latest.Status.ProcessedItems, baseItems...)
				latest.Status.ProcessedItems = append(latest.Status.ProcessedItems, concurrentExtra)
				if err := c.Status().Update(b.Context(), latest); err != nil {
					b.Fatal(err)
				}
				checkpoint.start(baseItems)
				b.StartTimer()

				if err := opts.PublishStatus(b.Context(), bridgePayload); err != nil {
					b.Fatal(err)
					}
			}
		})
	}
}
