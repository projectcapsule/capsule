// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package generic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clientgocache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/runtime/indexers/tenantresource"
)

func BenchmarkReplicationAdmissionFreshness(b *testing.B) {
	for _, tenants := range []int{1, 100, 1000} {
		for _, scenario := range []string{"unprotected", "deny", "allow", "missing-parent", "legacy-unprotected", "forged-manager", "forged-owner", "marker-add-allow", "marker-add-deny", "marker-add-cross-tenant", "terminating-finalizer-removal", "terminating-update"} {
			b.Run(fmt.Sprintf("tenants=%d/%s", tenants, scenario), func(b *testing.B) {
				protected := scenario == "deny" || scenario == "allow"
				c, req := replicationAdmissionFixture(b, false, protected, tenants)
				if scenario == "allow" || scenario == "forged-manager" {
					req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
				}
				if scenario == "missing-parent" {
					req.OldObject.Raw = []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a","labels":{"protection.projectcapsule.dev/replications":"true"}}}`)
				}
				terminating := strings.HasPrefix(scenario, "terminating-")
				tracking := scenario == "legacy-unprotected" || scenario == "forged-manager" || scenario == "forged-owner" || terminating
				if tracking {
					req.OldObject.Raw = []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a","labels":{"projectcapsule.dev/managed-by":"replications"}}}`)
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
				parents := &capsulev1beta2.TenantResourceList{}
				require.NoError(b, c.List(b.Context(), parents))
				for i := range parents.Items {
					require.NoError(b, index.Add(&parents.Items[i]))
					parent := &parents.Items[i]
					if tracking && parent.Namespace == "tenant-a" {
						owner := meta.ReplicationFieldOwnerPrefix(parent.Name, parent.Namespace) + "/" + parent.Status.ProcessedItems[0].FieldOwner("")
						fields := fmt.Sprintf(`{"manager":%q}`, owner)
						if strings.HasPrefix(scenario, "forged-") {
							fields += `,{"manager":"2lclct9cwq6mg/tenant-a/tenant-a/0/raw-0/"}`
						}
						req.OldObject.Raw = []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"item","namespace":"tenant-a","labels":{"projectcapsule.dev/managed-by":"replications"},"managedFields":[%s]}}`, fields))
					}
				}
				req.Object = req.OldObject
				if terminating {
					// The pruned target is gone from its parent's status while a
					// third-party finalizer keeps it deleting.
					pruneReplicationParentItems(b, c, false)
					old := &unstructured.Unstructured{}
					require.NoError(b, old.UnmarshalJSON(req.OldObject.Raw))
					old.SetUID("item-uid")
					old.SetDeletionTimestamp(&metav1.Time{Time: metav1.Now().Rfc3339Copy().Time})
					old.SetFinalizers([]string{"example.com/hold"})
					require.NoError(b, unstructured.SetNestedField(old.Object, "value", "data", "key"))
					next := old.DeepCopy()
					next.SetFinalizers(nil)
					if scenario == "terminating-update" {
						require.NoError(b, unstructured.SetNestedField(next.Object, "changed", "data", "key"))
					}
					var err error
					req.OldObject.Raw, err = old.MarshalJSON()
					require.NoError(b, err)
					req.Object.Raw, err = next.MarshalJSON()
					require.NoError(b, err)
					req.Operation = admissionv1.Update
				}
				if strings.HasPrefix(scenario, "marker-add-") {
					next := &metav1.PartialObjectMetadata{}
					require.NoError(b, json.Unmarshal(req.Object.Raw, next))
					next.Labels = map[string]string{meta.ReplicationProtectionLabel: meta.ValueTrue}
					var err error
					req.Object.Raw, err = json.Marshal(next)
					require.NoError(b, err)
					if scenario == "marker-add-allow" {
						req.UserInfo.Username = "system:serviceaccount:tenant-a:runner"
					}
					if scenario == "marker-add-cross-tenant" {
						req.UserInfo.Username = "system:serviceaccount:tenant-b:runner"
					}
				}
				lists, reads := 0, 0
				c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						lists++
						selector := (&client.ListOptions{}).ApplyOptions(opts).FieldSelector
						if selector == nil {
							b.Fatal("unindexed lookup")
						}
						field := tenantresource.ProtectedIndexerFieldName
						key, ok := selector.RequiresExactMatch(field)
						if !ok {
							field = tenantresource.FieldOwnerIndexerFieldName
							key, ok = selector.RequiresExactMatch(field)
						}
						if !ok {
							b.Fatal("incorrect lookup field")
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
					},
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						reads++
						return c.Get(ctx, key, obj, opts...)
					},
				})
				handler := ReplicaHandler().OnUpdate(c, c, admission.NewDecoder(c.Scheme()), nil)
				b.ReportAllocs()
				for b.Loop() {
					response := handler(b.Context(), req)
					wantDenied := scenario == "deny" || scenario == "missing-parent" || scenario == "forged-owner" || scenario == "marker-add-deny" || scenario == "marker-add-cross-tenant" || scenario == "terminating-update"
					if (response != nil) != wantDenied || (response != nil && response.Result.Code != 403) {
						b.Fatal("unexpected admission decision")
					}
				}
				b.ReportMetric(float64(lists)/float64(b.N), "indexed-lists/op")
				b.ReportMetric(float64(reads)/float64(b.N), "parent-reads/op")
			})
		}
	}
}
