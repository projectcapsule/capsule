// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package generic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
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
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	mockclient "github.com/projectcapsule/capsule/internal/mocks/client"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/processor"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
	"github.com/projectcapsule/capsule/pkg/runtime/indexers/tenantresource"
	"github.com/projectcapsule/capsule/pkg/runtime/ssa"
)

func TestReplicationPolicyAdmission(t *testing.T) {
	for _, global := range []bool{false, true} {
		for _, protected := range []bool{false, true} {
			for _, authorized := range []bool{false, true} {
				t.Run(fmt.Sprintf("global=%t/protected=%t/authorized=%t", global, protected, authorized), func(t *testing.T) {
					c, req := replicationAdmissionFixture(t, global, protected, 1)
					if authorized {
						req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
					}
					for _, handler := range []func(context.Context, admission.Request) *admission.Response{ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil), ReplicaHandler().OnDelete(c, c, admission.NewDecoder(c.Scheme()), nil)} {
						response := handler(t.Context(), req)
						wantDenied := protected && !authorized
						if wantDenied && (response == nil || response.Allowed || response.Result.Code != 403) {
							t.Fatalf("expected policy denial, got %#v", response)
						}
						if !wantDenied && response != nil {
							t.Fatalf("expected allowed chain continuation, got %#v", response)
						}
						req.Namespace = "tenant-b"
						if response := handler(t.Context(), req); response != nil {
							t.Fatalf("policy leaked to other namespace: %#v", response)
						}
						req.Namespace = "tenant-a"
					}
				})
			}
		}
	}
}

func BenchmarkReplicationPolicyAdmission(b *testing.B) {
	for _, n := range []int{1, 100} {
		for _, protected := range []bool{false, true} {
			b.Run(fmt.Sprintf("tenants=%d/protected=%t", n, protected), func(b *testing.B) {
				c, req := replicationAdmissionFixture(b, false, protected, n)
				handler := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
				b.ReportAllocs()
				for b.Loop() {
					response := handler(b.Context(), req)
					if (response != nil) != protected {
						b.Fatal("unexpected admission decision")
					}
				}
			})
		}
	}
}

// The fake client verifies indexed query semantics, not production cache latency.
func replicationAdmissionFixture(t testing.TB, global, protected bool, tenants int, targetNamespaces ...string) (client.Client, admission.Request) {
	t.Helper()
	return replicationAdmissionFixtureFor(t, global, protected, tenants, corev1.SchemeGroupVersion.WithKind("ConfigMap"), targetNamespaces...)
}

func replicationAdmissionFixtureFor(t testing.TB, global, protected bool, tenants int, target schema.GroupVersionKind, targetNamespaces ...string) (client.Client, admission.Request) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	if err := capsulev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	targetNamespace := "tenant-a"
	if len(targetNamespaces) > 0 {
		targetNamespace = targetNamespaces[0]
	}
	mapper := k8smeta.NewDefaultRESTMapper(nil)
	mapper.Add(target, k8smeta.RESTScopeNamespace)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithReturnManagedFields()
	for _, obj := range []client.Object{&capsulev1beta2.GlobalTenantResource{}, &capsulev1beta2.TenantResource{}} {
		index := tenantresource.ProtectedItems{Obj: obj}
		builder.WithIndex(obj, index.Field(), index.Func())
		owner := tenantresource.FieldOwner{Obj: obj}
		builder.WithIndex(obj, owner.Field(), owner.Func())
	}
	for i := range tenants {
		namespace := targetNamespace
		if i > 0 {
			namespace = fmt.Sprintf("other-tenant-%d", i)
		}
		status := capsulev1beta2.TenantResourceCommonStatus{
			ServiceAccount: &meta.NamespacedRFC1123ObjectReferenceWithNamespace{Name: "runner", Namespace: meta.RFC1123SubdomainName(namespace)},
			ProcessedItems: meta.ProcessedItems{{LastApply: metav1.Now(), Group: target.Group, Version: target.Version, Kind: target.Kind, Namespace: namespace, Name: "item", Tenant: namespace, Origin: "0/raw-0", Policy: &apiruntime.ResourceTemplatePolicy{Creation: apiruntime.ResourceCreationPolicyMerge, Protect: new(protected)}}},
		}
		if global {
			builder.WithObjects(&capsulev1beta2.GlobalTenantResource{Name: namespace, Status: capsulev1beta2.GlobalTenantResourceStatus{TenantResourceCommonStatus: status}})
		} else {
			builder.WithObjects(&capsulev1beta2.TenantResource{Name: "parent", Namespace: namespace, Status: capsulev1beta2.TenantResourceStatus{TenantResourceCommonStatus: status}})
		}
	}
	parentName, parentNamespace := "parent", targetNamespace
	if global {
		parentName, parentNamespace = targetNamespace, ""
	}
	owner := (gvk.ResourceID{Namespace: targetNamespace, Tenant: targetNamespace, Origin: "0/raw-0"}).FieldManager(meta.ReplicationFieldOwnerPrefix(parentName, parentNamespace))
	raw, err := json.Marshal(map[string]any{"apiVersion": target.GroupVersion().String(), "kind": target.Kind, "metadata": map[string]any{"name": "item", "namespace": targetNamespace, "managedFields": []metav1.ManagedFieldsEntry{{Manager: owner}}}})
	require.NoError(t, err)
	return builder.Build(), admission.Request{OldObject: runtime.RawExtension{Raw: raw}, Object: runtime.RawExtension{Raw: raw}, Kind: metav1.GroupVersionKind(target), Name: "item", Namespace: targetNamespace, UserInfo: authenticationv1.UserInfo{Username: "tenant-owner"}}
}

func TestReplicationProtectionWithoutIndexedParent(t *testing.T) {
	for _, marker := range []string{meta.ProtectedByCapsuleLabel, meta.ReplicationProtectionLabel} {
		for _, operation := range []string{"update", "remove protection", "null labels", "delete"} {
			t.Run(marker+"/"+operation, func(t *testing.T) {
				c, req := replicationAdmissionFixture(t, false, false, 1)
				value := meta.ValueControllerReplications
				if marker == meta.ReplicationProtectionLabel {
					value = meta.ValueTrue
				}
				req.OldObject.Raw = []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a","labels":{%q:%q}}}`, marker, value))
				req.Object = req.OldObject
				if operation == "remove protection" {
					req.Object.Raw = []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a"}}`)
				}
				if operation == "null labels" {
					req.Object.Raw = []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a","labels":null}}`)
				}
				reads, lists, namespaceReads := 0, 0, 0
				c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
						if ns, ok := obj.(*corev1.Namespace); ok {
							namespaceReads++
							require.Equal(t, client.ObjectKey{Name: req.Namespace}, key)
							ns.Name = key.Name
							return nil
						}
						reads++
						return errors.New("unexpected read")
					},
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						lists++
						require.NotNil(t, (&client.ListOptions{}).ApplyOptions(opts).FieldSelector)
						return c.List(ctx, list, opts...)
					},
				})
				handler := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
				if operation == "delete" {
					handler = ReplicaHandler().OnDelete(c, c, admission.NewDecoder(c.Scheme()), nil)
				}
				response := handler(t.Context(), req)
				require.NotNil(t, response, "fresh protection must survive a stale or empty status index")
				require.False(t, response.Allowed)
				require.EqualValues(t, 403, response.Result.Code)
				require.Contains(t, response.Result.Message, "protected by a capsule replication")
				require.Zero(t, reads)
				if operation == "delete" {
					require.Equal(t, 1, namespaceReads)
				} else {
					require.Zero(t, namespaceReads)
				}
				require.Equal(t, 2, lists)
			})
		}
	}
}

func TestReplicationAdmissionVerifiesServiceAccount(t *testing.T) {
	for _, global := range []bool{false, true} {
		for _, state := range []string{"current", "replaced identity", "different service account", "unprotected", "target removed", "not found", "read error"} {
			t.Run(fmt.Sprintf("global=%t/%s", global, state), func(t *testing.T) {
				c, req := replicationAdmissionFixture(t, global, true, 1)
				req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
				reads := 0
				reader := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if state == "read error" {
						return errors.New("unavailable")
					}
					if state == "not found" {
						key.Name = "missing"
					}
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					var status *capsulev1beta2.TenantResourceCommonStatus
					switch obj := obj.(type) {
					case *capsulev1beta2.TenantResource:
						status = &obj.Status.TenantResourceCommonStatus
					case *capsulev1beta2.GlobalTenantResource:
						status = &obj.Status.TenantResourceCommonStatus
					}
					switch state {
					case "replaced identity":
						obj.SetUID("replacement")
					case "different service account":
						status.ServiceAccount.Name = "replacement"
					case "unprotected":
						status.ProcessedItems[0].Policy.Protect = new(false)
					case "target removed":
						status.ProcessedItems = nil
					}
					return nil
				}})
				response := ReplicaHandler().OnUpdate(c, reader, admission.NewDecoder(c.Scheme()), nil)(t.Context(), req)
				if state == "current" {
					require.Nil(t, response)
				} else {
					require.NotNil(t, response)
					require.False(t, response.Allowed)
					if state == "read error" {
						require.Contains(t, response.Result.Message, "unavailable")
					} else {
						require.EqualValues(t, 403, response.Result.Code)
					}
				}
				require.Equal(t, 1, reads)
			})
		}
	}
}

func TestReplicationAdmissionDependencyFailures(t *testing.T) {
	for _, scenario := range []string{"global list", "local list", "malformed old object"} {
		t.Run(scenario, func(t *testing.T) {
			c, req := replicationAdmissionFixture(t, false, false, 1)
			failure := errors.New("index unavailable")
			c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				_, global := list.(*capsulev1beta2.GlobalTenantResourceList)
				if (global && scenario == "global list") || (!global && scenario == "local list") {
					return failure
				}
				return c.List(ctx, list, opts...)
			}})
			if scenario == "malformed old object" {
				req.OldObject.Raw = []byte("{")
			}
			response := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)(t.Context(), req)
			require.NotNil(t, response)
			require.False(t, response.Allowed)
			if scenario != "malformed old object" {
				require.Contains(t, response.Result.Message, failure.Error())
			}
		})
	}
}

func TestReplicationAdmissionControllerSkipsLookups(t *testing.T) {
	t.Setenv(configuration.EnvironmentServiceaccountName, "capsule-controller")
	t.Setenv(configuration.EnvironmentControllerNamespace, "capsule-system")
	request := admission.Request{UserInfo: authenticationv1.UserInfo{Username: "system:serviceaccount:capsule-system:capsule-controller"}}
	for _, handler := range []func(context.Context, admission.Request) *admission.Response{
		ReplicaHandler().OnCreate(nil, nil, nil, nil), ReplicaHandler().OnUpdate(nil, nil, nil, nil), ReplicaHandler().OnDelete(nil, nil, nil, nil),
	} {
		require.Nil(t, handler(t.Context(), request))
	}
}

func TestReplicationLegacyTrackingRequiresCurrentPolicy(t *testing.T) {
	for _, global := range []bool{false, true} {
		for _, marker := range []string{meta.CreatedByCapsuleLabel, meta.NewManagedByCapsuleLabel} {
			for _, state := range []string{"unprotected", "legacy adopted", "empty index", "legacy", "protected", "recreated", "missing", "read error", "different target", "never applied", "other protected manager"} {
				t.Run(fmt.Sprintf("global=%t/%s/%s", global, marker, state), func(t *testing.T) {
					c, req := replicationAdmissionFixture(t, global, false, 2)
					parentName, parentNamespace := "parent", "tenant-a"
					if global {
						parentName, parentNamespace = "tenant-a", ""
					}
					id := gvk.ResourceID{Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "item", Tenant: "tenant-a", Origin: "0/raw-0"}
					owner := meta.ReplicationFieldOwnerPrefix(parentName, parentNamespace) + "/" + id.FieldOwner("")
					req.OldObject.Raw = []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a","labels":{%q:"replications"},"managedFields":[{"manager":%q}]}}`, marker, owner))
					if state == "other protected manager" {
						status := capsulev1beta2.TenantResourceCommonStatus{ProcessedItems: meta.ProcessedItems{{ResourceID: id, LastApply: metav1.Now(), Policy: &apiruntime.ResourceTemplatePolicy{Protect: new(true)}}}}
						var peer client.Object
						if global {
							peer = &capsulev1beta2.GlobalTenantResource{Name: parentName + "-peer", Status: capsulev1beta2.GlobalTenantResourceStatus{TenantResourceCommonStatus: status}}
						} else {
							peer = &capsulev1beta2.TenantResource{Name: parentName + "-peer", Namespace: parentNamespace, Status: capsulev1beta2.TenantResourceStatus{TenantResourceCommonStatus: status}}
						}
						require.NoError(t, c.Create(t.Context(), peer))
						old := &metav1.PartialObjectMetadata{}
						require.NoError(t, json.Unmarshal(req.OldObject.Raw, old))
						old.ManagedFields = append(old.ManagedFields, metav1.ManagedFieldsEntry{Manager: meta.ReplicationFieldOwnerPrefix(peer.GetName(), peer.GetNamespace()) + "/" + id.FieldOwner("")})
						var err error
						req.OldObject.Raw, err = json.Marshal(old)
						require.NoError(t, err)
					}
					// Removing the marker in the submitted object must not bypass protection.
					req.Object.Raw = []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a"}}`)
					indexed := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if state == "empty index" {
							return nil
						}
						if state == "other protected manager" {
							selector := (&client.ListOptions{}).ApplyOptions(opts).FieldSelector
							if _, protectedIndex := selector.RequiresExactMatch(tenantresource.ProtectedIndexerFieldName); protectedIndex {
								return nil
							}
						}
						return c.List(ctx, list, opts...)
					}})
					reader := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, namespace := obj.(*corev1.Namespace); namespace {
							return nil
						}
						if state == "read error" {
							return errors.New("parent unavailable")
						}
						if state == "missing" {
							key.Name = "missing"
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						var items meta.ProcessedItems
						switch parent := obj.(type) {
						case *capsulev1beta2.GlobalTenantResource:
							items = parent.Status.ProcessedItems
						case *capsulev1beta2.TenantResource:
							items = parent.Status.ProcessedItems
						}
						switch state {
						case "legacy", "legacy adopted":
							items[0].Policy = nil
							items[0].Created = state == "legacy"
						case "protected":
							items[0].Policy.Protect = new(true)
						case "never applied":
							items[0].LastApply = metav1.Time{}
						case "different target":
							items[0].Namespace = "tenant-b"
						case "recreated":
							obj.SetUID("replacement")
						}
						return nil
					}})
					for _, call := range []func(context.Context, admission.Request) *admission.Response{
						ReplicaHandler().OnUpdate(indexed, reader, admission.NewDecoder(c.Scheme()), nil),
						ReplicaHandler().OnDelete(indexed, reader, admission.NewDecoder(c.Scheme()), nil),
					} {
						response := call(t.Context(), req)
						if state == "unprotected" || state == "legacy adopted" {
							require.Nil(t, response)
							continue
						}
						require.NotNil(t, response)
						require.False(t, response.Allowed)
						if state == "read error" {
							require.Contains(t, response.Result.Message, "parent unavailable")
						} else {
							require.EqualValues(t, 403, response.Result.Code)
							require.Contains(t, response.Result.Message, "protected by a capsule replication")
						}
					}
				})
			}
		}
	}
}

func TestReplicationTrackingWithForgedManager(t *testing.T) {
	for _, global := range []bool{false, true} {
		for _, tc := range []struct {
			name, username string
			unknownOnly    bool
			staleIdentity  bool
			explicitMarker bool
			allow          bool
		}{
			{name: "verified manager", username: "system:serviceaccount:tenant-a:runner", allow: true},
			{name: "tenant owner", username: "tenant-owner"},
			{name: "other tenant manager", username: "system:serviceaccount:other-tenant-1:runner"},
			{name: "unknown parent", username: "system:serviceaccount:tenant-a:runner", unknownOnly: true},
			{name: "replaced parent", username: "system:serviceaccount:tenant-a:runner", staleIdentity: true},
			{name: "pending protected status", username: "system:serviceaccount:tenant-a:runner", explicitMarker: true},
		} {
			t.Run(fmt.Sprintf("global=%t/%s", global, tc.name), func(t *testing.T) {
				c, req := replicationAdmissionFixture(t, global, false, 2)
				req.UserInfo.Username = tc.username
				id := gvk.ResourceID{Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "item", Tenant: "tenant-a", Origin: "0/raw-0"}
				parentName, parentNamespace := "parent", "tenant-a"
				if global {
					parentName, parentNamespace = "tenant-a", ""
				}
				old := &metav1.PartialObjectMetadata{}
				require.NoError(t, json.Unmarshal(req.OldObject.Raw, old))
				old.Labels = map[string]string{meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications}
				old.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "2lclct9cwq6mg/" + id.FieldOwner("")}}
				if !tc.unknownOnly {
					old.ManagedFields = append(old.ManagedFields, metav1.ManagedFieldsEntry{Manager: meta.ReplicationFieldOwnerPrefix(parentName, parentNamespace) + "/" + id.FieldOwner("")})
				}
				if tc.explicitMarker {
					old.Labels[meta.ReplicationProtectionLabel] = meta.ValueTrue
				}
				var err error
				req.OldObject.Raw, err = json.Marshal(old)
				require.NoError(t, err)
				reads := 0
				reader := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, namespace := obj.(*corev1.Namespace); namespace {
						return nil
					}
					reads++
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if tc.staleIdentity {
						obj.SetUID("replacement")
					}
					return nil
				}})
				for _, handler := range []func(context.Context, admission.Request) *admission.Response{
					ReplicaHandler().OnUpdate(c, reader, admission.NewDecoder(c.Scheme()), nil),
					ReplicaHandler().OnDelete(c, reader, admission.NewDecoder(c.Scheme()), nil),
				} {
					reads = 0
					response := handler(t.Context(), req)
					if tc.allow {
						require.Nil(t, response)
						require.Equal(t, 1, reads, "reuse the authoritative parent read")
					} else {
						require.NotNil(t, response)
						require.EqualValues(t, 403, response.Result.Code)
					}
				}
			})
		}
	}
}

func TestReplicationPruneAdoptedTarget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		protected bool
		legacy    bool
		failure   types.PatchType
	}{
		{name: "explicit unprotected"},
		{name: "protected", protected: true},
		{name: "protected metadata failure retries", protected: true, failure: types.JSONPatchType},
		{name: "protected prune failure retries", protected: true, failure: types.ApplyPatchType},
		{name: "legacy adopted", legacy: true},
		{name: "metadata failure retries", failure: types.JSONPatchType},
		{name: "prune failure retries", failure: types.ApplyPatchType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, req := replicationAdmissionFixture(t, false, tc.protected, 2)
			parent := &capsulev1beta2.TenantResource{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "tenant-a", Name: "parent"}, parent))
			if tc.legacy {
				parent.Status.ProcessedItems[0].Policy = nil
				require.NoError(t, c.Update(t.Context(), parent))
			}
			prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, parent.Namespace)
			owner := prefix + "/" + parent.Status.ProcessedItems[0].FieldOwner("")
			require.NoError(t, c.Create(t.Context(), &corev1.Namespace{Name: "tenant-a"}))
			seed := &corev1.ConfigMap{APIVersion: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "item", Data: map[string]string{"external": "retained"}}
			require.NoError(t, c.Patch(t.Context(), seed, client.Apply, client.FieldOwner("external")))
			desired := &corev1.ConfigMap{APIVersion: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "item", Data: map[string]string{"managed": "removed"}}
			require.NoError(t, c.Patch(t.Context(), desired, client.Apply, client.FieldOwner(owner)))
			require.NoError(t, c.Patch(t.Context(), desired, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"projectcapsule.dev/managed-by":"replications"}}}`)), client.FieldOwner(meta.ResourceControllerFieldOwnerPrefix())))

			if tc.protected {
				require.NoError(t, c.Patch(t.Context(), desired, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"protection.projectcapsule.dev/replications":"true"}}}`)), client.FieldOwner(meta.ResourceControllerFieldOwnerPrefix())))
			}
			req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
			handler := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
			failure := tc.failure
			reads, writes := 0, 0
			admitted := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, underlying client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					return underlying.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					writes++
					if patch.Type() == failure {
						return errors.New("injected cleanup failure")
					}
					old := &unstructured.Unstructured{}
					old.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
					if err := underlying.Get(ctx, client.ObjectKeyFromObject(obj), old); err != nil {
						return err
					}
					var err error
					req.OldObject.Raw, err = json.Marshal(old)
					if err != nil {
						return err
					}
					preview := fake.NewClientBuilder().WithScheme(c.Scheme()).WithReturnManagedFields().WithObjects(old).Build()
					next := obj.DeepCopyObject().(client.Object)
					if err := preview.Patch(ctx, next, patch, opts...); err != nil {
						return err
					}
					req.Object.Raw, err = json.Marshal(next)
					if err != nil {
						return err
					}
					if response := handler(ctx, req); response != nil && !response.Allowed {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New(response.Result.Message))
					}
					return underlying.Patch(ctx, obj, patch, opts...)
				},
			})
			mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
			mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), k8smeta.RESTScopeNamespace)
			p := processor.Processor{GatherClient: c, Mapper: mapper}
			items := parent.DeepCopy().Status.ProcessedItems
			opts := processor.ProcessorOptions{FieldOwnerPrefix: prefix, Prune: true}
			if failure != "" {
				require.Error(t, p.Reconcile(t.Context(), logr.Discard(), admitted, &items, processor.Accumulator{}, opts))
				require.Len(t, items, 1, "failed cleanup must remain tracked for retry")
				require.Contains(t, items[0].Message, "injected cleanup failure")
				retained := &corev1.ConfigMap{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(seed), retained))
				require.Equal(t, map[string]string{"external": "retained", "managed": "removed"}, retained.Data)
				failure = ""
			}
			reads, writes = 0, 0
			require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), admitted, &items, processor.Accumulator{}, opts))
			require.Equal(t, 1, reads, "cleanup reuses the authoritative ownership read")
			if tc.failure == "" {
				require.Equal(t, 2, writes, "cleanup needs one metadata patch and one SSA prune")
			}
			require.Empty(t, items)
			actual := &corev1.ConfigMap{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(seed), actual))
			require.Equal(t, map[string]string{"external": "retained"}, actual.Data)
			require.NotContains(t, actual.Labels, meta.NewManagedByCapsuleLabel)
		})
	}
}

func TestReplicationRecreatedProtectedTarget(t *testing.T) {
	for _, global := range []bool{false, true} {
		t.Run(fmt.Sprintf("global=%t", global), func(t *testing.T) {
			c, req := replicationAdmissionFixture(t, global, true, 1)
			var peer client.Object
			var id gvk.ResourceID
			if global {
				parent := &capsulev1beta2.GlobalTenantResource{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "tenant-a"}, parent))
				id = parent.Status.ProcessedItems[0].ResourceID
				parent.Name = "replacement-parent"
				parent.ResourceVersion = ""
				parent.UID = "replacement-parent-uid"
				parent.Status.ServiceAccount.Name = "replacement-runner"
				peer = parent
			} else {
				parent := &capsulev1beta2.TenantResource{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "tenant-a", Name: "parent"}, parent))
				id = parent.Status.ProcessedItems[0].ResourceID
				parent.Name = "replacement-parent"
				parent.ResourceVersion = ""
				parent.UID = "replacement-parent-uid"
				parent.Status.ServiceAccount.Name = "replacement-runner"
				peer = parent
			}
			require.NoError(t, c.Create(t.Context(), peer))
			owner := meta.ReplicationFieldOwnerPrefix(peer.GetName(), peer.GetNamespace()) + "/" + id.FieldOwner("")
			// The server supplies the replacement's current metadata. Only the new
			// replication owns it; the former replication still has an old status item.
			req.OldObject.Raw = []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a","uid":"replacement-target","labels":{%q:"true"},"managedFields":[{"manager":%q}]}}`, meta.ReplicationProtectionLabel, owner))
			req.Object = req.OldObject
			call := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
			req.UserInfo.Username = "system:serviceaccount:tenant-a:replacement-runner"
			require.Nil(t, call(t.Context(), req), "current owning replication must be allowed")
			req.UserInfo.Username = "tenant-owner"
			response := call(t.Context(), req)
			require.NotNil(t, response, "ordinary users must be denied")
			require.False(t, response.Allowed)
			req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
			response = call(t.Context(), req)
			require.NotNil(t, response, "stale status must not authorize the former replication on the replacement")
			require.EqualValues(t, 403, response.Result.Code)
			forged := &metav1.PartialObjectMetadata{}
			require.NoError(t, json.Unmarshal(req.Object.Raw, forged))
			parentName, parentNamespace := "parent", "tenant-a"
			if global {
				parentName, parentNamespace = "tenant-a", ""
			}
			forged.ManagedFields = append(forged.ManagedFields, metav1.ManagedFieldsEntry{Manager: meta.ReplicationFieldOwnerPrefix(parentName, parentNamespace) + "/" + id.FieldOwner("")})
			var err error
			req.Object.Raw, err = json.Marshal(forged)
			require.NoError(t, err)
			response = call(t.Context(), req)
			require.NotNil(t, response, "a forged new field manager must not restore the former identity's authority")
			require.EqualValues(t, 403, response.Result.Code)
		})
	}
}

func TestGeneratorOriginMigrationPreservesProtectedAdmissionAndScopedReconcile(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprintf("scoped=%t", scoped), func(t *testing.T) {
			_, req := replicationAdmissionFixture(t, true, true, 1)
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, capsulev1beta2.AddToScheme(scheme))
			seedParent := &capsulev1beta2.GlobalTenantResource{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "gtr-tenant-a"},
				Status: capsulev1beta2.GlobalTenantResourceStatus{
					TenantResourceCommonStatus: capsulev1beta2.TenantResourceCommonStatus{
						ServiceAccount: &meta.NamespacedRFC1123ObjectReferenceWithNamespace{Name: "runner", Namespace: "tenant-a"},
					},
				},
			}
			builder := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(seedParent).
				WithStatusSubresource(&capsulev1beta2.GlobalTenantResource{}, &capsulev1beta2.TenantResource{}).
				WithReturnManagedFields()
			for _, obj := range []client.Object{&capsulev1beta2.GlobalTenantResource{}, &capsulev1beta2.TenantResource{}} {
				index := tenantresource.ProtectedItems{Obj: obj}
				builder.WithIndex(obj, index.Field(), index.Func())
				owner := tenantresource.FieldOwner{Obj: obj}
				builder.WithIndex(obj, owner.Field(), owner.Func())
			}
			c := builder.Build()
			parent := &capsulev1beta2.GlobalTenantResource{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "tenant-a"}, parent))
			require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a"}}))

			prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, "")
			legacyID := gvk.ResourceID{
				TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
					TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"},
					Origin:           "0/generator-0-2",
				},
				Version:   "v1",
				Kind:      "ConfigMap",
				Namespace: "tenant-a",
				Name:      "item",
			}
			legacyOwner := prefix + "/" + legacyID.FieldOwner("")

			now := metav1.Now()
			statusPolicy := &apiruntime.ResourceTemplatePolicy{
				Creation: apiruntime.ResourceCreationPolicyOwner,
				Protect:  new(true),
			}
			repPolicy := &apiruntime.ResourceReplicationPolicy{
				Creation: apiruntime.ResourceCreationPolicyOwner,
				Deletion: apiruntime.ResourceDeletionPolicyRemove,
				Protect:  new(true),
			}
			parent.Status.ProcessedItems = meta.ProcessedItems{{
				ResourceID: legacyID,
				ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
					Type:      meta.ReadyCondition,
					Status:    metav1.ConditionTrue,
					Created:   true,
					LastApply: now,
					Policy:    statusPolicy,
				},
			}}
			require.NoError(t, c.Status().Update(t.Context(), parent))

			desired := &corev1.ConfigMap{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "item"},
				Data:       map[string]string{"val": "initial"},
			}
			require.NoError(t, c.Patch(t.Context(), desired, client.Apply, client.FieldOwner(legacyOwner)))
			require.NoError(t, c.Patch(
				t.Context(),
				desired,
				client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"projectcapsule.dev/created-by":"replications","projectcapsule.dev/managed-by":"replications","protection.projectcapsule.dev/replications":"true"}}}`)),
				client.FieldOwner(meta.ResourceControllerFieldOwnerPrefix()),
			))

			req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
			handler := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
			admitted := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					old := &unstructured.Unstructured{}
					old.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
					if err := underlying.Get(ctx, client.ObjectKeyFromObject(obj), old); err != nil {
						return err
					}
					var err error
					req.OldObject.Raw, err = json.Marshal(old)
					if err != nil {
						return err
					}
					preview := fake.NewClientBuilder().WithScheme(c.Scheme()).WithReturnManagedFields().WithObjects(old).Build()
					next := obj.DeepCopyObject().(client.Object)
					if err := preview.Patch(ctx, next, patch, opts...); err != nil {
						return err
					}
					req.Object.Raw, err = json.Marshal(next)
					if err != nil {
						return err
					}
					if response := handler(ctx, req); response != nil && !response.Allowed {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New(response.Result.Message))
					}
					return underlying.Patch(ctx, obj, patch, opts...)
				},
			})

			mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
			mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), k8smeta.RESTScopeNamespace)
			p := processor.Processor{
				GatherClient:      c,
				Mapper:            mapper,
				ReplicationOwners: ssa.NewReplicationOwnerResolver(c, c),
			}

			newID := gvk.ResourceID{
				TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
					TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"},
					Origin:           "0/generator-0-0",
				},
				Version:   "v1",
				Kind:      "ConfigMap",
				Namespace: "tenant-a",
				Name:      "item",
			}
			updatedObj := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata":   map[string]any{"namespace": "tenant-a", "name": "item"},
				"data":       map[string]any{"val": "updated-via-impersonation"},
			}}
			acc := processor.Accumulator{}
			processor.AccumulatorAdd(acc, newID, processor.AccumulatorObject{
				Origin: newID.TenantResourceIDWithOrigin,
				Object: updatedObj,
				Policy: repPolicy,
			})
			opts := processor.ProcessorOptions{
				FieldOwnerPrefix: prefix,
				Prune:            true,
				Force:            false,
				PublishStatus: func(ctx context.Context, bridge meta.ProcessedItems) error {
					latest := &capsulev1beta2.GlobalTenantResource{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
						return err
					}
					if scoped {
						latest.Status.ProcessedItems.ReplaceScope("tenant-a", "tenant-a", bridge)
					} else {
						latest.Status.ProcessedItems = append(meta.ProcessedItems(nil), bridge...)
					}
					return c.Status().Update(ctx, latest)
				},
			}

			if scoped {
				scopedItems, err := p.ReconcileNamespace(t.Context(), logr.Discard(), admitted, parent.Status.ProcessedItems, acc, opts, processor.Scope{Tenant: "tenant-a", Namespace: "tenant-a"})
				require.NoError(t, err)
				require.Len(t, scopedItems, 1)
				require.Equal(t, "0/generator-0-0", scopedItems[0].Origin)
			} else {
				items := append(meta.ProcessedItems(nil), parent.Status.ProcessedItems...)
				require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), admitted, &items, acc, opts))
				require.Len(t, items, 1)
				require.Equal(t, "0/generator-0-0", items[0].Origin)
			}

			actual := &corev1.ConfigMap{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "tenant-a", Name: "item"}, actual))
			require.Equal(t, "updated-via-impersonation", actual.Data["val"])
		})
	}
}

func TestOverlappingSharedTargetMigrationPreservesMixedProtectionSnapshotDuringBridge(t *testing.T) {
	_, req := replicationAdmissionFixture(t, true, true, 1)
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))

	seedParent := &capsulev1beta2.GlobalTenantResource{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "gtr-tenant-a"},
		Status: capsulev1beta2.GlobalTenantResourceStatus{
			TenantResourceCommonStatus: capsulev1beta2.TenantResourceCommonStatus{
				ServiceAccount: &meta.NamespacedRFC1123ObjectReferenceWithNamespace{Name: "runner", Namespace: "tenant-a"},
			},
		},
	}
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(seedParent).
		WithStatusSubresource(&capsulev1beta2.GlobalTenantResource{}, &capsulev1beta2.TenantResource{}).
		WithReturnManagedFields()
	for _, obj := range []client.Object{&capsulev1beta2.GlobalTenantResource{}, &capsulev1beta2.TenantResource{}} {
		index := tenantresource.ProtectedItems{Obj: obj}
		builder.WithIndex(obj, index.Field(), index.Func())
		owner := tenantresource.FieldOwner{Obj: obj}
		builder.WithIndex(obj, owner.Field(), owner.Func())
	}
	c := builder.Build()
	parent := &capsulev1beta2.GlobalTenantResource{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "tenant-a"}, parent))
	require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a"}}))

	prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, "")
	legacyID1 := gvk.ResourceID{
		TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
			TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"},
			Origin:           "0/generator-0-1",
		},
		Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "shared-item",
	}
	legacyID2 := gvk.ResourceID{
		TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
			TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"},
			Origin:           "0/generator-0-2",
		},
		Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "shared-item",
	}
	owner1 := prefix + "/" + legacyID1.FieldOwner("")
	owner2 := prefix + "/" + legacyID2.FieldOwner("")

	now := metav1.Now()
	protectedPolicy := &apiruntime.ResourceTemplatePolicy{Creation: apiruntime.ResourceCreationPolicyOwner, Protect: new(true)}
	unprotectedPolicy := &apiruntime.ResourceTemplatePolicy{Creation: apiruntime.ResourceCreationPolicyOwner, Protect: new(false)}
	repPolicy := &apiruntime.ResourceReplicationPolicy{Creation: apiruntime.ResourceCreationPolicyOwner, Deletion: apiruntime.ResourceDeletionPolicyRemove, Protect: new(true)}

	// Re-index parent by updating Status + Metadata so fake client's ProtectedItems field indexer registers protected shared-item.
	parent.Status.ProcessedItems = meta.ProcessedItems{
		{ResourceID: legacyID1, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now, Policy: protectedPolicy}},
		{ResourceID: legacyID2, ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Created: true, LastApply: now, Policy: unprotectedPolicy}},
	}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))

	desired1 := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "shared-item"}, Data: map[string]string{"k1": "v1"}}
	desired2 := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "shared-item"}, Data: map[string]string{"k2": "v2"}}
	require.NoError(t, c.Patch(t.Context(), desired1, client.Apply, client.FieldOwner(owner1)))
	require.NoError(t, c.Patch(t.Context(), desired2, client.Apply, client.FieldOwner(owner2)))
	require.NoError(t, c.Patch(
		t.Context(),
		desired1,
		client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"projectcapsule.dev/created-by":"replications","projectcapsule.dev/managed-by":"replications","protection.projectcapsule.dev/replications":"true"}}}`)),
		client.FieldOwner(meta.ResourceControllerFieldOwnerPrefix()),
	))

	req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
	handler := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
	admitted := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			old := &unstructured.Unstructured{}
			old.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
			if err := underlying.Get(ctx, client.ObjectKeyFromObject(obj), old); err != nil {
				return err
			}
			var err error
			req.OldObject.Raw, err = json.Marshal(old)
			if err != nil {
				return err
			}
			preview := fake.NewClientBuilder().WithScheme(c.Scheme()).WithReturnManagedFields().WithObjects(old).Build()
			next := obj.DeepCopyObject().(client.Object)
			if err := preview.Patch(ctx, next, patch, opts...); err != nil {
				return err
			}
			req.Object.Raw, err = json.Marshal(next)
			if err != nil {
				return err
			}
			req.Name = obj.GetName()
			req.Namespace = obj.GetNamespace()
			if response := handler(ctx, req); response != nil && !response.Allowed {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New(response.Result.Message))
			}
			return underlying.Patch(ctx, obj, patch, opts...)
		},
	})

	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), k8smeta.RESTScopeNamespace)
	p := processor.Processor{GatherClient: c, Mapper: mapper, ReplicationOwners: ssa.NewReplicationOwnerResolver(c, c)}

	newID0 := gvk.ResourceID{TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"}, Origin: "0/generator-0-0"}, Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "shared-item"}
	newID1 := gvk.ResourceID{TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"}, Origin: "0/generator-0-1"}, Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "shared-item"}

	acc := processor.Accumulator{}
	processor.AccumulatorAdd(acc, newID0, processor.AccumulatorObject{Origin: newID0.TenantResourceIDWithOrigin, Object: &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"namespace": "tenant-a", "name": "shared-item"}, "data": map[string]any{"k1": "v1-migrated"}}}, Policy: repPolicy})
	processor.AccumulatorAdd(acc, newID1, processor.AccumulatorObject{Origin: newID1.TenantResourceIDWithOrigin, Object: &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"namespace": "tenant-a", "name": "shared-item"}, "data": map[string]any{"k2": "v2-migrated"}}}, Policy: repPolicy})

	opts := processor.ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		Force:            false,
		PublishStatus: func(ctx context.Context, bridge meta.ProcessedItems) error {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
				return err
			}
			latest.Status.ProcessedItems.UpdateItems(bridge)
			return c.Status().Update(ctx, latest)
		},
	}

	items := append(meta.ProcessedItems(nil), parent.Status.ProcessedItems...)
	require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), admitted, &items, acc, opts))
	require.Len(t, items, 2)
}

func TestReplicationProtectedAdoptedTargetRecoversLostAppliedEvidenceUnderImpersonation(t *testing.T) {
	_, req := replicationAdmissionFixture(t, true, true, 1)

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))

	seedParent := &capsulev1beta2.GlobalTenantResource{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "gtr-adopted-recover-uid"},
		Status: capsulev1beta2.GlobalTenantResourceStatus{
			TenantResourceCommonStatus: capsulev1beta2.TenantResourceCommonStatus{
				ServiceAccount: &meta.NamespacedRFC1123ObjectReferenceWithNamespace{Name: "runner", Namespace: "tenant-a"},
			},
		},
	}
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(seedParent).
		WithStatusSubresource(&capsulev1beta2.GlobalTenantResource{}, &capsulev1beta2.TenantResource{}).
		WithReturnManagedFields()
	for _, obj := range []client.Object{&capsulev1beta2.GlobalTenantResource{}, &capsulev1beta2.TenantResource{}} {
		index := tenantresource.ProtectedItems{Obj: obj}
		builder.WithIndex(obj, index.Field(), index.Func())
		owner := tenantresource.FieldOwner{Obj: obj}
		builder.WithIndex(obj, owner.Field(), owner.Func())
	}
	c := builder.Build()
	parent := &capsulev1beta2.GlobalTenantResource{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "tenant-a"}, parent))
	require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a"}}))

	prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, "")
	legacyID := gvk.ResourceID{
		TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
			TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"},
			Origin:           "0/generator-0-1",
		},
		Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "adopted-protected-item",
	}
	newID := gvk.ResourceID{
		TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
			TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"},
			Origin:           "0/generator-0-0",
		},
		Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "adopted-protected-item",
	}
	oldOwner := prefix + "/" + legacyID.FieldOwner("")
	newOwner := prefix + "/" + newID.FieldOwner("")

	// Pre-existing adopted target (no created-by=replications label!) already protected on live API server
	// under oldOwner before controller crashed prior to status publication (Created=false, zero LastApply, nil Policy).
	existing := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "adopted-protected-item"},
		Data:       map[string]string{"foreign": "keep", "managed": "v1"},
	}
	require.NoError(t, c.Patch(t.Context(), existing, client.Apply, client.FieldOwner("foreign-user")))
	adoptedPatch := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "adopted-protected-item"},
		Data:       map[string]string{"managed": "v1"},
	}
	require.NoError(t, c.Patch(t.Context(), adoptedPatch, client.Apply, client.ForceOwnership, client.FieldOwner(oldOwner)))
	require.NoError(t, c.Patch(
		t.Context(),
		adoptedPatch,
		client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"projectcapsule.dev/managed-by":"replications","protection.projectcapsule.dev/replications":"true"}}}`)),
		client.FieldOwner(meta.ResourceControllerFieldOwnerPrefix()),
	))

	parent.Status.ProcessedItems = meta.ProcessedItems{
		{
			ResourceID: legacyID,
			ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
				Type:    meta.ReadyCondition,
				Status:  metav1.ConditionFalse,
				Created: false,
			},
		},
	}
	require.NoError(t, c.Status().Update(t.Context(), parent))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))

	req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
	handler := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
	admitted := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			old := &unstructured.Unstructured{}
			old.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
			if err := underlying.Get(ctx, client.ObjectKeyFromObject(obj), old); err != nil {
				return err
			}
			var err error
			req.OldObject.Raw, err = json.Marshal(old)
			if err != nil {
				return err
			}
			preview := fake.NewClientBuilder().WithScheme(c.Scheme()).WithReturnManagedFields().WithObjects(old).Build()
			next := obj.DeepCopyObject().(client.Object)
			if err := preview.Patch(ctx, next, patch, opts...); err != nil {
				return err
			}
			req.Object.Raw, err = json.Marshal(next)
			if err != nil {
				return err
			}
			req.Name = obj.GetName()
			req.Namespace = obj.GetNamespace()
			if response := handler(ctx, req); response != nil && !response.Allowed {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New(response.Result.Message))
			}
			return underlying.Patch(ctx, obj, patch, opts...)
		},
	})

	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), k8smeta.RESTScopeNamespace)
	p := processor.Processor{GatherClient: c, Mapper: mapper, ReplicationOwners: ssa.NewReplicationOwnerResolver(c, c)}

	repPolicy := &apiruntime.ResourceReplicationPolicy{
		Creation: apiruntime.ResourceCreationPolicyMerge,
		Deletion: apiruntime.ResourceDeletionPolicyOrphan,
		Protect:  new(true),
		Force:    true,
	}
	acc := processor.Accumulator{}
	processor.AccumulatorAdd(acc, newID, processor.AccumulatorObject{
		Origin: newID.TenantResourceIDWithOrigin,
		Object: &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"namespace": "tenant-a", "name": "adopted-protected-item"},
			"data":       map[string]any{"managed": "v2"},
		}},
		Policy: repPolicy,
	})

	opts := processor.ProcessorOptions{
		FieldOwnerPrefix: prefix,
		Prune:            true,
		Adopt:            true,
		Force:            true,
		PublishStatus: func(ctx context.Context, bridge meta.ProcessedItems) error {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
				return err
			}
			latest.Status.ProcessedItems.UpdateItems(bridge)
			return c.Status().Update(ctx, latest)
		},
		ReadStatus: func(ctx context.Context) (meta.ProcessedItems, error) {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(parent), latest); err != nil {
				return nil, err
			}
			return append(meta.ProcessedItems(nil), latest.Status.ProcessedItems...), nil
		},
	}

	items := append(meta.ProcessedItems(nil), parent.Status.ProcessedItems...)
	require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), admitted, &items, acc, opts))
	require.Len(t, items, 1)
	require.False(t, items[0].Created, "adopted target must remain Created=false after recovery")
	require.False(t, items[0].LastApply.IsZero(), "LastApply evidence must be recovered")
	require.NotNil(t, items[0].Policy)
	require.True(t, items[0].Policy.IsProtected())

	actual := &corev1.ConfigMap{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "tenant-a", Name: "adopted-protected-item"}, actual))
	require.Equal(t, "keep", actual.Data["foreign"], "foreign adopted fields must remain untouched")
	require.Equal(t, "v2", actual.Data["managed"])

	var mgrs []string
	for _, mf := range actual.ManagedFields {
		mgrs = append(mgrs, mf.Manager)
	}
	require.Contains(t, mgrs, newOwner)
	require.NotContains(t, mgrs, oldOwner)

	// Part 2: Protected-to-unprotected recovery — live object still carries
	// protection.projectcapsule.dev/replications=true under oldOwner, status has
	// nil Policy and zero LastApply, and desired policy sets Protect=false.
	unprotectName := "adopted-unprotect-item"
	legacyUnprotectID := gvk.ResourceID{
		TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
			TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"},
			Origin:           "0/generator-0-1",
		},
		Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: unprotectName,
	}
	newUnprotectID := gvk.ResourceID{
		TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
			TenantResourceID: gvk.TenantResourceID{Tenant: "tenant-a"},
			Origin:           "0/generator-0-0",
		},
		Version: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: unprotectName,
	}
	oldUnprotectOwner := prefix + "/" + legacyUnprotectID.FieldOwner("")
	newUnprotectOwner := prefix + "/" + newUnprotectID.FieldOwner("")

	seedUnprotect := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: unprotectName},
		Data:       map[string]string{"foreign": "keep", "managed": "v1"},
	}
	require.NoError(t, c.Patch(t.Context(), seedUnprotect, client.Apply, client.FieldOwner("foreign-user")))
	adoptedUnprotect := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: unprotectName},
		Data:       map[string]string{"managed": "v1"},
	}
	require.NoError(t, c.Patch(t.Context(), adoptedUnprotect, client.Apply, client.ForceOwnership, client.FieldOwner(oldUnprotectOwner)))
	require.NoError(t, c.Patch(
		t.Context(),
		adoptedUnprotect,
		client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"projectcapsule.dev/managed-by":"replications","protection.projectcapsule.dev/replications":"true"}}}`)),
		client.FieldOwner(meta.ResourceControllerFieldOwnerPrefix()),
	))

	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	parent.Status.ProcessedItems = meta.ProcessedItems{
		{
			ResourceID: legacyUnprotectID,
			ObjectReferenceStatusCondition: meta.ObjectReferenceStatusCondition{
				Type:    meta.ReadyCondition,
				Status:  metav1.ConditionFalse,
				Created: false,
			},
		},
	}
	require.NoError(t, c.Status().Update(t.Context(), parent))

	unprotectPolicy := &apiruntime.ResourceReplicationPolicy{
		Creation: apiruntime.ResourceCreationPolicyMerge,
		Deletion: apiruntime.ResourceDeletionPolicyOrphan,
		Protect:  new(false),
		Force:    true,
	}
	accUnprotect := processor.Accumulator{}
	processor.AccumulatorAdd(accUnprotect, newUnprotectID, processor.AccumulatorObject{
		Origin: newUnprotectID.TenantResourceIDWithOrigin,
		Object: &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"namespace": "tenant-a", "name": unprotectName},
			"data":       map[string]any{"managed": "v2"},
		}},
		Policy: unprotectPolicy,
	})

	itemsUnprotect := append(meta.ProcessedItems(nil), parent.Status.ProcessedItems...)
	require.NoError(t, p.Reconcile(t.Context(), logr.Discard(), admitted, &itemsUnprotect, accUnprotect, opts))
	require.Len(t, itemsUnprotect, 1)
	require.False(t, itemsUnprotect[0].Created, "adopted target must remain Created=false after protected-to-unprotected recovery")
	require.NotNil(t, itemsUnprotect[0].Policy)
	require.False(t, itemsUnprotect[0].Policy.IsProtected(), "final status policy must reflect Protect=false after apply completes")

	actualUnprotect := &corev1.ConfigMap{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "tenant-a", Name: unprotectName}, actualUnprotect))
	require.Equal(t, "keep", actualUnprotect.Data["foreign"])
	require.Equal(t, "v2", actualUnprotect.Data["managed"])
	require.NotEqual(t, "true", actualUnprotect.Labels["protection.projectcapsule.dev/replications"], "protection label must be removed after apply")

	var mgrsUnprotect []string
	for _, mf := range actualUnprotect.ManagedFields {
		mgrsUnprotect = append(mgrsUnprotect, mf.Manager)
	}
	require.Contains(t, mgrsUnprotect, newUnprotectOwner)
	require.NotContains(t, mgrsUnprotect, oldUnprotectOwner)
}

func TestReplicationProtectionUsesBoundedManager(t *testing.T) {
	for _, state := range []string{"protected", "unprotected", "foreign tenant", "never applied"} {
		t.Run(state, func(t *testing.T) {
			target := &unstructured.Unstructured{}
			target.SetAPIVersion("v1")
			target.SetKind("ConfigMap")
			target.SetName("bounded")
			target.SetNamespace(strings.Repeat("n", 63))
			id := gvk.NewResourceID(target, strings.Repeat("t", 63), "0/raw-0")
			item := meta.ObjectReferenceStatus{ResourceID: id, LastApply: metav1.Now(), Policy: &apiruntime.ResourceTemplatePolicy{Protect: new(state != "unprotected")}}
			if state == "never applied" {
				item.LastApply = metav1.Time{}
			}
			parent := &capsulev1beta2.GlobalTenantResource{Name: "bounded-parent", Status: capsulev1beta2.GlobalTenantResourceStatus{ProcessedItems: meta.ProcessedItems{item}}}
			prefix := meta.ReplicationFieldOwnerPrefix(parent.Name, "")
			if state == "foreign tenant" {
				id.Tenant = strings.Repeat("t", 62) + "b"
			}
			target.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: id.FieldManager(prefix)}})
			matched, protected := replicationTargetProtection(parent, target, id.GetGVKKey(""))
			require.Equal(t, state == "protected" || state == "unprotected", matched)
			require.Equal(t, state == "protected", protected)
		})
	}
}

func BenchmarkReplicationBoundedManagerAdmission(b *testing.B) {
	for _, length := range []int{10, 63} {
		for _, global := range []bool{false, true} {
			for _, tenants := range []int{1, 100} {
				for _, state := range []string{"allow", "deny", "skip"} {
					b.Run(fmt.Sprintf("namespace-length=%d/global=%t/tenants=%d/%s", length, global, tenants, state), func(b *testing.B) {
						namespace := strings.Repeat("n", length)
						base, req := replicationAdmissionFixture(b, global, state != "skip", tenants, namespace)
						calls := &mockclient.CallCounter{}
						c := interceptor.NewClient(base.(client.WithWatch), calls.Interceptors())
						if state == "allow" {
							req.UserInfo.Username = "system:serviceaccount:" + namespace + ":runner"
						}
						h := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
						b.ReportAllocs()
						for b.Loop() {
							response := h(b.Context(), req)
							if (response != nil) != (state == "deny") {
								b.Fatalf("unexpected decision: %#v", response)
							}
						}
						calls.Report(b)
					})
				}
			}
		}
	}
}

// Pruning removes the item from the tenant-a parent's status before deletion.
func pruneReplicationParentItems(t testing.TB, c client.Client, global bool) {
	t.Helper()
	var parent client.Object = &capsulev1beta2.TenantResource{}
	key := client.ObjectKey{Namespace: "tenant-a", Name: "parent"}
	if global {
		parent, key = &capsulev1beta2.GlobalTenantResource{}, client.ObjectKey{Name: "tenant-a"}
	}
	require.NoError(t, c.Get(t.Context(), key, parent))
	switch parent := parent.(type) {
	case *capsulev1beta2.TenantResource:
		parent.Status.ProcessedItems = nil
	case *capsulev1beta2.GlobalTenantResource:
		parent.Status.ProcessedItems = nil
	}
	require.NoError(t, c.Update(t.Context(), parent))
}

// A pruned copy keeps its tracking labels and replication field manager while
// third-party finalizers delay its removal; the parent no longer lists it.
func replicationTerminatingFixture(t testing.TB, global bool, marker string, change func(old, next *unstructured.Unstructured)) (client.Client, admission.Request) {
	t.Helper()
	c, req := replicationAdmissionFixture(t, global, false, 2)
	pruneReplicationParentItems(t, c, global)

	value := meta.ValueControllerReplications
	if marker == meta.ReplicationProtectionLabel {
		value = meta.ValueTrue
	}
	old := &unstructured.Unstructured{}
	require.NoError(t, old.UnmarshalJSON(req.OldObject.Raw))
	old.SetUID("item-uid")
	old.SetLabels(map[string]string{marker: value})
	old.SetDeletionTimestamp(&metav1.Time{Time: metav1.Now().Rfc3339Copy().Time})
	old.SetFinalizers([]string{"example.com/hold", "finalizers.fluxcd.io"})
	require.NoError(t, unstructured.SetNestedField(old.Object, "value", "data", "key"))

	next := old.DeepCopy()
	next.SetFinalizers([]string{"finalizers.fluxcd.io"})
	next.SetManagedFields(append(next.GetManagedFields(), metav1.ManagedFieldsEntry{Manager: "helm-controller"}))
	if change != nil {
		change(old, next)
	}

	var err error
	req.OldObject.Raw, err = old.MarshalJSON()
	require.NoError(t, err)
	req.Object.Raw, err = next.MarshalJSON()
	require.NoError(t, err)
	req.Operation = admissionv1.Update
	return c, req
}

func TestReplicationTerminatingFinalizerRemoval(t *testing.T) {
	cases := []struct {
		name   string
		marker string
		change func(old, next *unstructured.Unstructured)
		allow  bool
	}{
		{name: "finalizer removal", marker: meta.NewManagedByCapsuleLabel, allow: true},
		{name: "legacy marker finalizer removal", marker: meta.CreatedByCapsuleLabel, allow: true},
		{name: "all finalizers removed", marker: meta.NewManagedByCapsuleLabel, allow: true, change: func(_, next *unstructured.Unstructured) {
			next.SetFinalizers(nil)
		}},
		{name: "not terminating", marker: meta.NewManagedByCapsuleLabel, change: func(old, next *unstructured.Unstructured) {
			old.SetDeletionTimestamp(nil)
			next.SetDeletionTimestamp(nil)
		}},
		{name: "changes data", marker: meta.NewManagedByCapsuleLabel, change: func(_, next *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(next.Object, "changed", "data", "key"))
		}},
		{name: "changes labels", marker: meta.NewManagedByCapsuleLabel, change: func(_, next *unstructured.Unstructured) {
			next.SetLabels(map[string]string{meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications, "extra": "label"})
		}},
		{name: "changes annotations", marker: meta.NewManagedByCapsuleLabel, change: func(_, next *unstructured.Unstructured) {
			next.SetAnnotations(map[string]string{"extra": "annotation"})
		}},
		{name: "adds finalizer", marker: meta.NewManagedByCapsuleLabel, change: func(old, next *unstructured.Unstructured) {
			next.SetFinalizers(append(old.GetFinalizers(), "example.com/other"))
		}},
		{name: "reorders finalizers", marker: meta.NewManagedByCapsuleLabel, change: func(old, next *unstructured.Unstructured) {
			old.SetFinalizers([]string{"a.example.com/one", "b.example.com/two", "c.example.com/three"})
			next.SetFinalizers([]string{"c.example.com/three", "a.example.com/one"})
		}},
		{name: "removes capsule finalizer", marker: meta.NewManagedByCapsuleLabel, change: func(old, next *unstructured.Unstructured) {
			old.SetFinalizers([]string{meta.ControllerFinalizer, "example.com/hold"})
			next.SetFinalizers([]string{"example.com/hold"})
		}},
		{name: "explicit protection label", marker: meta.ReplicationProtectionLabel},
		{name: "explicit protected-by label", marker: meta.ProtectedByCapsuleLabel},
	}
	for _, global := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("global=%t/%s", global, tc.name), func(t *testing.T) {
				c, req := replicationTerminatingFixture(t, global, tc.marker, tc.change)
				lists, reads := 0, 0
				c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						lists++
						return c.List(ctx, list, opts...)
					},
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						reads++
						return c.Get(ctx, key, obj, opts...)
					},
				})
				response := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)(t.Context(), req)
				if tc.allow {
					require.Nil(t, response)
					// The protected-item lookups still run; the parent is not read.
					require.Equal(t, 2, lists)
					require.Zero(t, reads)
					return
				}
				require.NotNil(t, response)
				require.False(t, response.Allowed)
				require.EqualValues(t, 403, response.Result.Code)
				require.Contains(t, response.Result.Message, "protected by a capsule replication")
			})
		}

		// A Scale carries no finalizers, so the exemption cannot apply to it.
		t.Run(fmt.Sprintf("global=%t/scale subresource", global), func(t *testing.T) {
			c, req, parent := replicationScaleFixture(t, global, false, 1)
			pruneReplicationParentItems(t, c, global)
			req.Operation = admissionv1.Update
			parent.metadata.Labels = map[string]string{meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications}
			parent.metadata.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Rfc3339Copy().Time}
			parent.metadata.Finalizers = []string{"example.com/hold"}
			response := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)(t.Context(), req)
			require.NotNil(t, response)
			require.False(t, response.Allowed)
			require.Contains(t, response.Result.Message, "protected by a capsule replication")
		})
	}
}
