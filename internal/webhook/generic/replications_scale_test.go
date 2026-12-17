// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package generic

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgocache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/indexers/tenantresource"
)

// scaleParent stands in for the API server: the handler must take the parent's
// labels and field managers from an authoritative read, never from the Scale.
type scaleParent struct {
	metadata *metav1.PartialObjectMetadata
	err      error
	reads    int
	lists    int
	// list replaces the fake client's scanning List in benchmarks.
	list func(client.ObjectList, ...client.ListOption) error
}

// A scale request names its parent only through Resource. Its objects are
// autoscaling Scales carrying the parent's UID and no labels or managers.
func replicationScaleFixture(t testing.TB, global, protected bool, tenants int) (client.Client, admission.Request, *scaleParent) {
	t.Helper()
	target := appsv1.SchemeGroupVersion.WithKind("Deployment")
	c, req := replicationAdmissionFixtureFor(t, global, protected, tenants, target)

	metadata := &metav1.PartialObjectMetadata{}
	require.NoError(t, admission.NewDecoder(c.Scheme()).DecodeRaw(req.OldObject, metadata))
	metadata.UID = "parent-uid"
	parent := &scaleParent{metadata: metadata}

	c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			out, ok := obj.(*metav1.PartialObjectMetadata)
			if !ok {
				return c.Get(ctx, key, obj, opts...)
			}
			parent.reads++
			require.Equal(t, target, out.GroupVersionKind())
			if parent.err != nil {
				return parent.err
			}
			if key != client.ObjectKeyFromObject(parent.metadata) {
				return apierrors.NewNotFound(schema.GroupResource{Group: target.Group, Resource: "deployments"}, key.Name)
			}
			parent.metadata.DeepCopyInto(out)
			return nil
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			parent.lists++
			require.NotNil(t, (&client.ListOptions{}).ApplyOptions(opts).FieldSelector)
			if parent.list != nil {
				return parent.list(list, opts...)
			}
			return c.List(ctx, list, opts...)
		},
	})

	raw := []byte(`{"apiVersion":"autoscaling/v1","kind":"Scale","metadata":{"name":"item","namespace":"tenant-a","uid":"parent-uid"},"spec":{"replicas":7}}`)
	req.Kind = metav1.GroupVersionKind{Group: "autoscaling", Version: "v1", Kind: "Scale"}
	req.Resource = metav1.GroupVersionResource{Group: target.Group, Version: target.Version, Resource: "deployments"}
	req.SubResource = scaleSubResource
	req.Object, req.OldObject = runtime.RawExtension{Raw: raw}, runtime.RawExtension{Raw: raw}

	return c, req, parent
}

func TestReplicationScaleAdmission(t *testing.T) {
	const owner, runner = "tenant-owner", "system:serviceaccount:tenant-a:runner"
	cases := []struct {
		name      string
		protected bool
		username  string
		namespace string
		change    func(*admission.Request, *scaleParent)
		denied    string
		errored   string
		reads     int
	}{
		{name: "protected replica denies its tenant owner", protected: true, username: owner, denied: "is managed by a"},
		{name: "protected replica denies an unrelated service account", protected: true, username: "system:serviceaccount:tenant-b:runner", denied: "is managed by a"},
		{name: "protected replica denies the autoscaler identity", protected: true, username: "system:serviceaccount:kube-system:horizontal-pod-autoscaler", denied: "is managed by a"},
		{name: "protected replica admits its replication service account", protected: true, username: runner, reads: 1},
		{name: "forged manager does not admit the service account", protected: true, username: runner, denied: "is managed by a", reads: 1, change: func(_ *admission.Request, parent *scaleParent) {
			parent.metadata.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl"}}
		}},
		{name: "unprotected replica stays scalable", username: owner, reads: 1, change: func(_ *admission.Request, parent *scaleParent) {
			parent.metadata.Labels = map[string]string{meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications}
		}},
		{name: "unreplicated workload stays scalable", protected: true, username: owner, reads: 1, change: func(req *admission.Request, parent *scaleParent) {
			req.Name, parent.metadata.Name, parent.metadata.ManagedFields = "own", "own", nil
		}},
		{name: "same name in another namespace stays scalable", protected: true, username: owner, namespace: "tenant-b", reads: 1, change: func(_ *admission.Request, parent *scaleParent) {
			parent.metadata.Namespace, parent.metadata.ManagedFields = "tenant-b", nil
		}},
		{name: "protection marker closes a lagging index", protected: true, username: owner, denied: "protected by a capsule replication", reads: 1, change: func(req *admission.Request, parent *scaleParent) {
			req.Name, parent.metadata.Name, parent.metadata.ManagedFields = "fresh", "fresh", nil
			parent.metadata.Labels = map[string]string{meta.ReplicationProtectionLabel: meta.ValueTrue}
		}},
		{name: "tracking marker without a known parent is denied", protected: true, username: owner, denied: "protected by a capsule replication", reads: 1, change: func(req *admission.Request, parent *scaleParent) {
			req.Name, parent.metadata.Name, parent.metadata.ManagedFields = "fresh", "fresh", nil
			parent.metadata.Labels = map[string]string{meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications}
		}},
		{name: "replaced parent is rejected", username: owner, errored: "was replaced", reads: 1, change: func(_ *admission.Request, parent *scaleParent) {
			parent.metadata.UID = types.UID("replacement")
		}},
		{name: "deleted parent leaves nothing to protect", username: owner, reads: 1, change: func(req *admission.Request, _ *scaleParent) {
			req.Name = "gone"
		}},
		{name: "parent read failure is not an allow", username: owner, errored: "unavailable", reads: 1, change: func(_ *admission.Request, parent *scaleParent) {
			parent.err = errors.New("unavailable")
		}},
		{name: "unknown parent resource is not an allow", protected: true, username: owner, errored: "no matches for", change: func(req *admission.Request, _ *scaleParent) {
			req.Resource.Resource = "widgets"
		}},
		{name: "malformed scale is not an allow", username: owner, errored: "unexpected", change: func(req *admission.Request, _ *scaleParent) {
			req.OldObject.Raw = []byte("{")
		}},
	}
	for _, global := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("global=%t/%s", global, tc.name), func(t *testing.T) {
				c, req, parent := replicationScaleFixture(t, global, tc.protected, 2)
				req.UserInfo.Username = tc.username
				if tc.namespace != "" {
					req.Namespace = tc.namespace
				}
				if tc.change != nil {
					tc.change(&req, parent)
				}
				response := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)(t.Context(), req)
				switch {
				case tc.denied != "":
					require.NotNil(t, response)
					require.False(t, response.Allowed)
					require.EqualValues(t, 403, response.Result.Code)
					require.Contains(t, response.Result.Message, tc.denied)
				case tc.errored != "":
					require.NotNil(t, response)
					require.False(t, response.Allowed)
					require.NotEqualValues(t, 403, response.Result.Code)
					require.Contains(t, response.Result.Message, tc.errored)
				default:
					require.Nil(t, response)
				}
				// The parent is read at most once, and only when the indexed
				// status cannot settle the request alone.
				require.Equal(t, tc.reads, parent.reads)
			})
		}
	}
}

// Other subresources reach the handler only through a custom registration.
// They keep the main-resource behavior and never trigger a parent read.
func TestReplicationScaleOnlyReadsParentForScale(t *testing.T) {
	c, req, parent := replicationScaleFixture(t, false, false, 1)
	req.SubResource = "status"
	req.Kind = metav1.GroupVersionKind(appsv1.SchemeGroupVersion.WithKind("Deployment"))
	require.Nil(t, ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)(t.Context(), req))
	require.Zero(t, parent.reads)
}

func TestReplicationScaleControllerSkipsLookups(t *testing.T) {
	t.Setenv(configuration.EnvironmentServiceaccountName, "capsule-controller")
	t.Setenv(configuration.EnvironmentControllerNamespace, "capsule-system")
	c, req, parent := replicationScaleFixture(t, false, true, 1)
	req.UserInfo.Username = "system:serviceaccount:capsule-system:capsule-controller"
	require.Nil(t, ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)(t.Context(), req))
	require.Zero(t, parent.reads)
	require.Zero(t, parent.lists)
}

// Scale admission must stay proportional to the request: indexed candidate
// selection plus one parent read, whatever the number of unrelated tenants.
func BenchmarkReplicationScaleAdmission(b *testing.B) {
	for _, tenants := range []int{1, 100, 1000} {
		for _, scenario := range []string{"unreplicated", "unprotected", "deny", "allow", "lagging-index"} {
			b.Run(fmt.Sprintf("tenants=%d/%s", tenants, scenario), func(b *testing.B) {
				c, req, parent := replicationScaleFixture(b, false, scenario == "deny" || scenario == "allow", tenants)
				switch scenario {
				case "allow":
					req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
				case "unreplicated", "lagging-index":
					req.Name, parent.metadata.Name, parent.metadata.ManagedFields = "own", "own", nil
					if scenario == "lagging-index" {
						parent.metadata.Labels = map[string]string{meta.ReplicationProtectionLabel: meta.ValueTrue}
					}
				}
				// Use the manager's client-go index implementation; fake List scans
				// unrelated objects and does not model the production lookup cost.
				index := clientgocache.NewIndexer(clientgocache.MetaNamespaceKeyFunc, clientgocache.Indexers{
					tenantresource.FieldOwnerIndexerFieldName: func(obj any) ([]string, error) {
						return (tenantresource.FieldOwner{}).Func()(obj.(client.Object)), nil
					},
					tenantresource.ProtectedIndexerFieldName: func(obj any) ([]string, error) {
						return (tenantresource.ProtectedItems{}).Func()(obj.(client.Object)), nil
					},
				})
				for i := range tenants {
					namespace := "tenant-a"
					if i > 0 {
						namespace = fmt.Sprintf("other-tenant-%d", i)
					}
					stored := &capsulev1beta2.TenantResource{}
					require.NoError(b, c.Get(b.Context(), client.ObjectKey{Namespace: namespace, Name: "parent"}, stored))
					require.NoError(b, index.Add(stored))
				}
				parent.list = func(list client.ObjectList, opts ...client.ListOption) error {
					selector := (&client.ListOptions{}).ApplyOptions(opts).FieldSelector
					field := tenantresource.ProtectedIndexerFieldName
					key, ok := selector.RequiresExactMatch(field)
					if !ok {
						field = tenantresource.FieldOwnerIndexerFieldName
						if key, ok = selector.RequiresExactMatch(field); !ok {
							b.Fatal("incorrect lookup field")
						}
					}
					if local, ok := list.(*capsulev1beta2.TenantResourceList); ok {
						matches, err := index.ByIndex(field, key)
						if err != nil {
							return err
						}
						for _, obj := range matches {
							local.Items = append(local.Items, *obj.(*capsulev1beta2.TenantResource).DeepCopy())
						}
					}
					return nil
				}
				handler := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
				parent.reads, parent.lists = 0, 0
				b.ReportAllocs()
				for b.Loop() {
					response := handler(b.Context(), req)
					wantDenied := scenario == "deny" || scenario == "lagging-index"
					if (response != nil) != wantDenied || (response != nil && response.Result.Code != 403) {
						b.Fatal("unexpected admission decision")
					}
				}
				b.ReportMetric(float64(parent.lists)/float64(b.N), "indexed-lists/op")
				b.ReportMetric(float64(parent.reads)/float64(b.N), "parent-reads/op")
			})
		}
	}
}
