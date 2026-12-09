// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package resources

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	mockclient "github.com/projectcapsule/capsule/internal/mocks/client"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/processor"
	tpl "github.com/projectcapsule/capsule/pkg/template"
)

func tenantResourceTemplateFixture(t testing.TB) (client.WithWatch, Collector, []capsulev1beta2.Tenant) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, capsulev1beta2.AddToScheme(scheme))
	mapper := k8smeta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), k8smeta.RESTScopeNamespace)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Namespace"), k8smeta.RESTScopeRoot)
	var objects []client.Object
	var tenants []capsulev1beta2.Tenant
	for _, name := range []string{"tenant-a", "tenant-b"} {
		tnt := capsulev1beta2.Tenant{Name: name}
		for _, suffix := range []string{"-system", "-sources", "-target", "-excluded"} {
			namespace := name + suffix
			tnt.Status.Namespaces = append(tnt.Status.Namespaces, namespace)
			objects = append(objects, &corev1.Namespace{Name: namespace, Labels: map[string]string{meta.TenantLabel: name, "profile": suffix[1:]}})
			if suffix == "-system" || suffix == "-sources" {
				objects = append(objects, &corev1.ConfigMap{
					Name: name + "-config", Namespace: namespace,
					Labels: map[string]string{name + "/source": namespace},
					Data:   map[string]string{"tenant": name, "source": namespace},
				})
			}
		}
		objects = append(objects, &tnt)
		tenants = append(tenants, tnt)
	}
	for i, tnt := range tenants {
		other := tenants[1-i].Name
		objects = append(objects,
			&corev1.Namespace{Name: tnt.Name + "-outside", Labels: map[string]string{meta.TenantLabel: other}},
			&corev1.ConfigMap{Name: tnt.Name + "-config", Namespace: tnt.Name + "-outside", Data: map[string]string{"tenant": other}},
		)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return c, NewCollector(c, mapper), tenants
}

func BenchmarkTenantResourceSourceTemplates(b *testing.B) {
	for _, scoped := range []bool{false, true} {
		for _, count := range []int{1, 2} {
			for _, mode := range []string{"named", "selector", "expressions", "denied"} {
				b.Run(fmt.Sprintf("bootstrap=%t/tenants=%d/%s", scoped, count, mode), func(b *testing.B) {
					ctx := ctrllog.IntoContext(b.Context(), logr.Discard())
					c, collector, tenants := tenantResourceTemplateFixture(b)
					calls := &mockclient.CallCounter{}
					sources := interceptor.NewClient(c, calls.Interceptors())
					parents := make([]*capsulev1beta2.TenantResource, count)
					for i, tnt := range tenants[:count] {
						reference := tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{tenant.name}}-sources", Name: "{{tenant.name}}-config"}
						switch mode {
						case "selector":
							reference.Name = ""
							reference.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"{{tenant.name}}/source": "{{tenant.name}}-sources"}}
						case "expressions":
							reference.Name = ""
							reference.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "{{tenant.name}}/source", Operator: metav1.LabelSelectorOpIn, Values: []string{"{{tenant.name}}-sources"}}}}
						case "denied":
							reference.Namespace = "{{tenant.name}}-outside"
						}
						parents[i] = &capsulev1beta2.TenantResource{Name: "replication", Namespace: tnt.Name + "-system", Spec: capsulev1beta2.TenantResourceSpec{
							TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{Resources: []capsulev1beta2.ResourceSpec{{
								NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": "target"}}, NamespacedItems: []tpl.ResourceReference{reference},
							}}},
						}}
					}
					full := &namespacedResourceController{collector: collector}
					bootstrap := &NamespaceTrigger{collector: collector}
					b.ReportAllocs()
					for b.Loop() {
						for i, tnt := range tenants[:count] {
							acc := processor.Accumulator{}
							var err error
							if scoped {
								target := &corev1.Namespace{Name: tnt.Name + "-target", Labels: map[string]string{meta.TenantLabel: tnt.Name, "profile": "target"}}
								err = bootstrap.gatherNamespacedResources(ctx, sources, logr.Discard(), parents[i], tnt, target, acc, &processor.SourceObjects{})
							} else {
								err = full.gatherResources(ctx, sources, logr.Discard(), parents[i], tnt, acc, &processor.SourceObjects{})
							}
							if mode == "denied" {
								if err == nil || !strings.Contains(err.Error(), "cross-namespace selection is not allowed") || len(acc) != 0 {
									b.Fatalf("expected forbidden source, got %v, %d items", err, len(acc))
								}
							} else if err != nil || len(acc) != 1 {
								b.Fatalf("source collection failed: %v, %d items", err, len(acc))
							}
						}
					}
					calls.Report(b)
				})
			}
		}
	}
}

func TestTenantResourceSourceTemplates(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprintf("namespace-bootstrap=%t", scoped), func(t *testing.T) {
			for _, test := range []struct {
				name      string
				reference tpl.ResourceReference
				wantError string
				readError bool
				rawOnly   bool
			}{
				{name: "raw items without source references", rawOnly: true},
				{name: "tenant namespace and name", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{tenant.name}}-sources", Name: "{{tenant.name}}-config"}},
				{name: "parent namespace", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{namespace}}", Name: "{{tenant.name}}-config"}},
				{name: "default parent namespace", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Name: "{{tenant.name}}-config"}},
				{name: "selector", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{namespace}}", Selector: &metav1.LabelSelector{
					MatchLabels:      map[string]string{"{{tenant.name}}/source": "{{namespace}}"},
					MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "{{tenant.name}}/source", Operator: metav1.LabelSelectorOpIn, Values: []string{"{{namespace}}"}}},
				}}},
				{name: "static reference", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: "tenant-a-sources", Name: "tenant-a-config"}},
				{name: "cross tenant", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{tenant.name}}-outside", Name: "{{tenant.name}}-config"}, wantError: "cross-namespace selection is not allowed"},
				{name: "cross tenant list", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{tenant.name}}-outside"}, wantError: "cross-namespace selection is not allowed"},
				{name: "cluster scope", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "Namespace", Name: "{{tenant.name}}-sources"}, wantError: "cluster-scoped kind"},
				{name: "invalid selector", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"bad key": "{{tenant.name}}"}}}, wantError: "templated label selector is invalid"},
				{name: "missing required source", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Name: "{{tenant.name}}-missing"}, wantError: "not found"},
				{name: "optional source", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Name: "{{tenant.name}}-missing", Optional: true}},
				{name: "source read error", reference: tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Name: "{{tenant.name}}-config"}, wantError: "source unavailable", readError: true},
			} {
				t.Run(test.name, func(t *testing.T) {
					c, collector, tenants := tenantResourceTemplateFixture(t)
					for _, tnt := range tenants {
						// The same authored reference is evaluated independently for each tenant.
						if test.name == "static reference" && tnt.Name != "tenant-a" {
							continue
						}
						reads := 0
						sourceClient := interceptor.NewClient(c, interceptor.Funcs{
							Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
								reads++
								if test.readError {
									return errors.New("source unavailable")
								}
								return cl.Get(ctx, key, obj, opts...)
							},
							List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
								reads++
								return cl.List(ctx, list, opts...)
							},
						})
						parent := &capsulev1beta2.TenantResource{Name: "replication", Namespace: tnt.Name + "-system", Spec: capsulev1beta2.TenantResourceSpec{
							TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{Resources: []capsulev1beta2.ResourceSpec{{
								NamespaceSelector:  &metav1.LabelSelector{MatchLabels: map[string]string{"profile": "target"}},
								NamespacedItems:    []tpl.ResourceReference{test.reference},
								AdditionalMetadata: &api.AdditionalMetadataSpec{Annotations: map[string]string{"target": "{{namespace}}", "tenant": "{{tenant.name}}"}},
							}}},
						}}
						if test.rawOnly {
							parent.Spec.Resources[0].NamespacedItems = nil
							parent.Spec.Resources[0].RawItems = []capsulev1beta2.RawExtension{{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"{{tenant.name}}-config"},"data":{"tenant":"{{tenant.name}}"}}`)}}
						}
						original := parent.DeepCopy()
						acc := processor.Accumulator{}
						var err error
						if scoped {
							target := &corev1.Namespace{Name: tnt.Name + "-target", Labels: map[string]string{meta.TenantLabel: tnt.Name, "profile": "target"}}
							r := &NamespaceTrigger{collector: collector}
							err = r.gatherNamespacedResources(t.Context(), sourceClient, logr.Discard(), parent, tnt, target, acc, &processor.SourceObjects{})
						} else {
							r := &namespacedResourceController{collector: collector}
							err = r.gatherResources(t.Context(), sourceClient, logr.Discard(), parent, tnt, acc, nil)
						}
						require.Equal(t, original, parent, "rendering must preserve the authored references and selectors")
						if test.wantError != "" {
							require.ErrorContains(t, err, test.wantError)
							require.Empty(t, acc)
							if !test.readError && test.wantError != "not found" {
								require.Zero(t, reads, "reject forbidden references before any source read")
							}
							if test.wantError == "cross-namespace selection is not allowed" {
								require.ErrorContains(t, err, tnt.Name+"-outside", "validate the rendered namespace")
							}
							continue
						}
						require.NoError(t, err)
						if test.reference.Optional {
							require.Empty(t, acc)
							continue
						}
						require.Len(t, acc, 1, "exclude non-selected namespaces and the other tenant's matching target")
						for _, item := range acc {
							require.Equal(t, tnt.Name, item.Resource.Tenant)
							require.Equal(t, tnt.Name+"-target", item.Resource.Namespace)
							object := (*item.Objects)[0].Object
							require.Equal(t, tnt.Name+"-config", object.GetName())
							require.Equal(t, map[string]string{"target": tnt.Name + "-target", "tenant": tnt.Name}, object.GetAnnotations())
							require.Equal(t, tnt.Name, object.Object["data"].(map[string]any)["tenant"])
							if test.reference.Selector != nil {
								require.NotContains(t, object.GetLabels(), tnt.Name+"/source")
							}
						}
						if test.rawOnly {
							require.Zero(t, reads)
						} else {
							require.Equal(t, 1, reads)
						}
					}
				})
			}
		})
	}
}

func TestTenantResourceSourceIdentityAndRenderedLabels(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		for _, mode := range []string{"named", "match-labels", "match-expressions", "combined"} {
			t.Run(fmt.Sprintf("bootstrap=%t/%s", scoped, mode), func(t *testing.T) {
				c, collector, tenants := tenantResourceTemplateFixture(t)
				for _, tnt := range tenants {
					parentNamespace, sourceNamespace := tnt.Name+"-system", tnt.Name+"-sources"
					source := &corev1.ConfigMap{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: sourceNamespace, Name: tnt.Name + "-config"}, source))
					source.Labels[tnt.Name+"/expression"] = "selected"
					source.Labels["keep"] = "original"
					require.NoError(t, c.Update(t.Context(), source))
					originalSource := source.DeepCopy()
					wantLabels := maps.Clone(source.Labels)
					reference := tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{tenant.name}}-sources"}
					if mode == "named" {
						reference.Name = "{{tenant.name}}-config"
					} else {
						reference.Selector = &metav1.LabelSelector{}
						if mode == "match-labels" || mode == "combined" {
							reference.Selector.MatchLabels = map[string]string{"{{tenant.name}}/source": "{{tenant.name}}-sources"}
							delete(wantLabels, tnt.Name+"/source")
						}
						if mode == "match-expressions" || mode == "combined" {
							reference.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "{{tenant.name}}/expression", Operator: metav1.LabelSelectorOpIn, Values: []string{"selected"}}}
							delete(wantLabels, tnt.Name+"/expression")
						}
					}
					parent := &capsulev1beta2.TenantResource{Name: "replication", Namespace: parentNamespace, Spec: capsulev1beta2.TenantResourceSpec{
						TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{Resources: []capsulev1beta2.ResourceSpec{{
							NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "profile", Operator: metav1.LabelSelectorOpIn, Values: []string{"system", "sources", "target"}}}},
							NamespacedItems:   []tpl.ResourceReference{reference},
						}}},
					}}
					originalParent := parent.DeepCopy()
					acc := processor.Accumulator{}
					if scoped {
						r := &NamespaceTrigger{collector: collector}
						for _, namespace := range []string{parentNamespace, sourceNamespace, tnt.Name + "-target", tnt.Name + "-excluded", "unrelated-target"} {
							target := &corev1.Namespace{}
							if namespace == "unrelated-target" {
								target.Name = namespace
								target.Labels = map[string]string{meta.TenantLabel: "other-tenant", "profile": "target"}
							} else {
								require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: namespace}, target))
							}
							require.NoError(t, r.gatherNamespacedResources(t.Context(), c, logr.Discard(), parent, tnt, target, acc, &processor.SourceObjects{}))
						}
					} else {
						r := &namespacedResourceController{collector: collector}
						require.NoError(t, r.gatherResources(t.Context(), c, logr.Discard(), parent, tnt, acc, nil))
					}
					require.Len(t, acc, 2, "replicate to the parent and selected target, skipping the actual source")
					var targets []string
					for _, item := range acc {
						require.Equal(t, tnt.Name, item.Resource.Tenant)
						targets = append(targets, item.Resource.Namespace)
						object := (*item.Objects)[0].Object
						require.Equal(t, item.Resource.Namespace, object.GetNamespace())
						require.Equal(t, sourceNamespace, object.Object["data"].(map[string]any)["source"])
						require.Equal(t, wantLabels, object.GetLabels(), "remove rendered selector keys while preserving unrelated labels")
					}
					require.ElementsMatch(t, []string{parentNamespace, tnt.Name + "-target"}, targets)
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
					require.Equal(t, originalSource, source, "collection must leave the source untouched")
					require.Equal(t, originalParent, parent, "rendering must leave the authored selector untouched")
				}
			})
		}
	}
}

func TestCollectorRejectsAmbiguousSourceNamespaces(t *testing.T) {
	c, collector, tenants := tenantResourceTemplateFixture(t)
	for _, tnt := range tenants {
		parent := &corev1.Namespace{Name: tnt.Name + "-system"}
		ref := tpl.ResourceReference{APIVersion: "v1", Kind: "ConfigMap", Name: "{{tenant.name}}-config", Namespace: "{{namespace}}"}
		other := ref
		other.Namespace = "{{tenant.name}}-sources"
		spec := capsulev1beta2.ResourceSpec{NamespacedItems: []tpl.ResourceReference{ref, other, ref, other}}
		opts := CollectorOptions{Iterator: NewCollectorIteratorOptions(&tnt, parent, spec), ValidatorNamespaces: tpl.NewNamespaceValidator(false, sets.New(tnt.Status.Namespaces...))}
		sources, err := collector.CollectNamespacedItems(t.Context(), c, opts, spec, parent, tnt)
		require.ErrorContains(t, err, "ambiguous replication sources")
		require.Nil(t, sources, "collisions must not produce partial replica inputs")
		// Distinct names remain independent, and repeated references still deduplicate.
		other.Name = tnt.Name + "-other"
		require.NoError(t, c.Create(t.Context(), &corev1.ConfigMap{Name: other.Name, Namespace: tnt.Name + "-sources", Data: map[string]string{"source": tnt.Name + "-sources"}}))
		spec.NamespacedItems = []tpl.ResourceReference{ref, other, ref, other}
		sources, err = collector.CollectNamespacedItems(t.Context(), c, opts, spec, parent, tnt)
		require.NoError(t, err)
		require.Len(t, sources, 2)
		var namespaces []string
		for key, source := range sources {
			require.Equal(t, key.Namespace, source.GetNamespace())
			require.Equal(t, key.Namespace, source.Object["data"].(map[string]any)["source"])
			namespaces = append(namespaces, key.Namespace)
		}
		require.ElementsMatch(t, []string{parent.Name, tnt.Name + "-sources"}, namespaces)
	}
}

func BenchmarkCollectorSourceCollision(b *testing.B) {
	for _, count := range []int{1, 2} {
		b.Run(fmt.Sprintf("tenants=%d", count), func(b *testing.B) {
			c, collector, tenants := tenantResourceTemplateFixture(b)
			calls := &mockclient.CallCounter{}
			reader := interceptor.NewClient(c, calls.Interceptors())
			ctx := ctrllog.IntoContext(b.Context(), logr.Discard())
			spec := capsulev1beta2.ResourceSpec{NamespacedItems: []tpl.ResourceReference{
				{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{namespace}}", Name: "{{tenant.name}}-config"},
				{APIVersion: "v1", Kind: "ConfigMap", Namespace: "{{tenant.name}}-sources", Name: "{{tenant.name}}-config"},
			}}
			b.ReportAllocs()
			for b.Loop() {
				for _, tnt := range tenants[:count] {
					parent := &corev1.Namespace{Name: tnt.Name + "-system"}
					opts := CollectorOptions{Sources: &processor.SourceObjects{}, Iterator: NewCollectorIteratorOptions(&tnt, parent, spec), ValidatorNamespaces: tpl.NewNamespaceValidator(false, sets.New(tnt.Status.Namespaces...))}
					items, err := collector.CollectNamespacedItems(ctx, reader, opts, spec, parent, tnt)
					if err == nil || !strings.Contains(err.Error(), "ambiguous replication sources") || len(items) != 0 {
						b.Fatalf("collision was not rejected: %v", err)
					}
				}
			}
			calls.Report(b)
		})
	}
}
