// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package resources

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	mockclient "github.com/projectcapsule/capsule/internal/mocks/client"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/processor"
	"github.com/projectcapsule/capsule/pkg/template"
)

func TestSourceConflictsAcrossResourceBlocks(t *testing.T) {
	for _, global := range []bool{false, true} {
		for _, scenario := range []string{"disjoint profiles", "source in non-targeting block", "unselected namespace", "foreign namespace", "unavailable source"} {
			name := "TenantResource/"
			if global {
				name = "GlobalTenantResource/"
			}
			t.Run(name+scenario, func(t *testing.T) {
				c, collector, tenants := tenantResourceTemplateFixture(t)
				tnt := tenants[0]
				gets, lists := 0, 0
				reader := interceptor.NewClient(c, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						gets++
						return c.Get(ctx, key, obj, opts...)
					},
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						lists++
						return c.List(ctx, list, opts...)
					},
				})
				resources := []capsulev1beta2.ResourceSpec{
					{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": "target"}}, NamespacedItems: []template.ResourceReference{{APIVersion: "v1", Kind: "ConfigMap", Name: tnt.Name + "-config", Namespace: tnt.Name + "-system"}}},
					{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": "excluded"}}, NamespacedItems: []template.ResourceReference{{APIVersion: "v1", Kind: "ConfigMap", Name: tnt.Name + "-config", Namespace: tnt.Name + "-sources"}}},
				}
				target := &corev1.Namespace{}
				targetName := tnt.Name + "-target"
				switch scenario {
				case "source in non-targeting block":
					resources[1].NamespaceSelector.MatchLabels["profile"] = "system"
					targetName = tnt.Name + "-system"
				case "unselected namespace":
					targetName = tnt.Name + "-sources"
				case "foreign namespace":
					targetName = tenants[1].Name + "-target"
				case "unavailable source":
					resources[1].NamespacedItems[0].Name = "missing"
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: targetName}, target))
				bootstrap := &NamespaceTrigger{collector: collector}
				acc := processor.Accumulator{}
				inputs := &processor.SourceObjects{}
				common := capsulev1beta2.TenantResourceCommonSpec{Resources: resources}
				var err error
				if global {
					parent := &capsulev1beta2.GlobalTenantResource{Name: "global", Spec: capsulev1beta2.GlobalTenantResourceSpec{TenantResourceCommonSpec: common}}
					err = bootstrap.gatherGlobalResources(t.Context(), reader, logr.Discard(), parent, tnt, target, acc, inputs)
				} else {
					parent := &capsulev1beta2.TenantResource{Name: "local", Namespace: tnt.Name + "-system", Spec: capsulev1beta2.TenantResourceSpec{TenantResourceCommonSpec: common}}
					err = bootstrap.gatherNamespacedResources(t.Context(), reader, logr.Discard(), parent, tnt, target, acc, inputs)
				}
				if scenario == "unavailable source" {
					require.ErrorContains(t, err, "not found")
					return
				}
				require.NoError(t, err)
				if scenario == "unselected namespace" || scenario == "foreign namespace" {
					require.Empty(t, acc)
					require.Equal(t, 0, gets)
					require.Equal(t, 0, lists)
					return
				}
				require.Equal(t, 2, gets, "each selected input is loaded once, including non-targeting blocks")
				require.Equal(t, 0, lists)
				require.Len(t, acc, 1)
				if scenario == "source in non-targeting block" {
					_, err = bootstrap.processor.ReconcileNamespace(t.Context(), logr.Discard(), reader, nil, acc, processor.ProcessorOptions{Sources: inputs}, processor.Scope{Tenant: tnt.Name, Namespace: target.Name})
					require.ErrorContains(t, err, "conflicts with a selected source")
				} else {
					require.NoError(t, inputs.ValidateTargets(acc))
					for _, item := range acc {
						require.Equal(t, tnt.Name+"-system", (*item.Objects)[0].Object.Object["data"].(map[string]any)["source"])
					}
				}
				for _, suffix := range []string{"-system", "-sources"} {
					actual := &corev1.ConfigMap{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: tnt.Name + suffix, Name: tnt.Name + "-config"}, actual))
					require.Equal(t, tnt.Name+suffix, actual.Data["source"])
					require.NotContains(t, actual.Labels, meta.CreatedByCapsuleLabel)
				}
			})
		}
	}
}

func BenchmarkBootstrapSourceBlocks(b *testing.B) {
	for _, count := range []int{1, 8, 32} {
		for _, tenantsCount := range []int{1, 2} {
			for _, selected := range []bool{false, true} {
				b.Run(fmt.Sprintf("blocks=%d/tenants=%d/selected=%t", count, tenantsCount, selected), func(b *testing.B) {
					c, collector, tenants := tenantResourceTemplateFixture(b)
					calls := &mockclient.CallCounter{}
					reader := interceptor.NewClient(c, calls.Interceptors())
					r := &NamespaceTrigger{collector: collector}
					parents := make([]*capsulev1beta2.TenantResource, tenantsCount)
					targets := make([]*corev1.Namespace, tenantsCount)
					for i, tnt := range tenants[:tenantsCount] {
						parent := &capsulev1beta2.TenantResource{Name: "parent", Namespace: tnt.Name + "-system"}
						for block := range count {
							profile := "excluded"
							if selected && block == 0 {
								profile = "target"
							}
							parent.Spec.Resources = append(parent.Spec.Resources, capsulev1beta2.ResourceSpec{
								NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": profile}},
								NamespacedItems:   []template.ResourceReference{{APIVersion: "v1", Kind: "ConfigMap", Namespace: tnt.Name + "-sources", Name: tnt.Name + "-config"}},
							})
						}
						parents[i] = parent
						targets[i] = &corev1.Namespace{Name: tnt.Name + "-target", Labels: map[string]string{meta.TenantLabel: tnt.Name, "profile": "target"}}
					}
					b.ReportAllocs()
					for b.Loop() {
						for i, tnt := range tenants[:tenantsCount] {
							acc := processor.Accumulator{}
							inputs := &processor.SourceObjects{}
							if err := r.gatherNamespacedResources(b.Context(), reader, logr.Discard(), parents[i], tnt, targets[i], acc, inputs); err != nil {
								b.Fatal(err)
							}
							if err := inputs.ValidateTargets(acc); err != nil || (len(acc) > 0) != selected {
								b.Fatalf("unexpected targets: %v, %d", err, len(acc))
							}
						}
					}
					calls.Report(b)
				})
			}
		}
	}
}
