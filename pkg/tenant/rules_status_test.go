// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/tenant"
)

type namespaceRuleReader struct {
	client.Reader
	gets    int
	failure string
}

func (r *namespaceRuleReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.gets++
	if fmt.Sprintf("%T", obj) == r.failure {
		return errors.New("rules unavailable")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func namespaceRuleStatusFixture(tb testing.TB, state string, selected bool, name string) (*namespaceRuleReader, *runtime.Scheme, *capsule.Tenant, *corev1.Namespace, []*rules.NamespaceRuleBodyNamespace) {
	tb.Helper()
	scheme := runtime.NewScheme()
	require.NoError(tb, corev1.AddToScheme(scheme))
	require.NoError(tb, capsule.AddToScheme(scheme))
	body := func(action rules.ActionType, value string) *rules.NamespaceRuleBodyNamespace {
		return &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Action: action, Storage: rules.NamespaceRuleEnforceStorageBody{Classes: rules.StorageClassEnforcement{Storage: []rules.ClassMatch{{Exact: []string{value}}}}}}}
	}
	tnt := &capsule.Tenant{Name: name, Spec: capsule.TenantSpec{Rules: []*rules.NamespaceRuleBodyTenant{
		{NamespaceRuleBodyNamespace: body(rules.ActionTypeAllow, "{{ .tenant.metadata.name }}-base")},
		{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": "restricted"}}, NamespaceRuleBodyNamespace: body(rules.ActionTypeDeny, "{{ .namespace.metadata.name }}-forbidden")},
	}}}
	ns := &corev1.Namespace{Name: name + "-ns"}
	if selected {
		ns.Labels = map[string]string{"profile": "restricted"}
	}
	wanted, err := tenant.BuildNamespaceRuleBodyStatus(scheme, ns, tnt)
	require.NoError(tb, err)
	status := &capsule.RuleStatus{Name: meta.NameForManagedRuleStatus(), Namespace: ns.Name, Generation: 2, Status: capsule.RuleStatusStatus{ObservedGeneration: 2, Rules: wanted}}
	objects := []client.Object{ns, tnt}
	switch state {
	case "pending":
		status.Status.ObservedGeneration = 0
		status.Status.Rules = nil
	case "stale":
		status.Status.ObservedGeneration = 1
		status.Status.Rules = []*rules.NamespaceRuleBodyNamespace{body(rules.ActionTypeAllow, "old-tenant")}
	}
	if state != "missing" {
		objects = append(objects, status)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return &namespaceRuleReader{Reader: c}, scheme, tnt, ns, wanted
}

func TestNamespaceRuleBodiesGenerationFallback(t *testing.T) {
	for _, state := range []string{"current", "pending", "stale", "missing"} {
		for _, selected := range []bool{true, false} {
			for _, name := range []string{"tenant-a", "tenant-b"} {
				t.Run(fmt.Sprintf("%s/%s/selected=%t", state, name, selected), func(t *testing.T) {
					reader, scheme, tnt, ns, wanted := namespaceRuleStatusFixture(t, state, selected, name)
					original := tnt.DeepCopy()
					got, err := tenant.GetNamespaceRuleBodies(t.Context(), reader, scheme, ns.Name, tnt)
					require.NoError(t, err)
					require.Equal(t, wanted, got)
					require.Equal(t, original, tnt)
					if state == "current" {
						require.Equal(t, 1, reader.gets)
					} else {
						require.Equal(t, 2, reader.gets)
					}
				})
			}
		}
	}
	for _, failure := range []string{"*v1beta2.RuleStatus", "*v1.Namespace"} {
		t.Run(failure, func(t *testing.T) {
			reader, scheme, tnt, ns, _ := namespaceRuleStatusFixture(t, "pending", true, "a")
			reader.failure = failure
			_, err := tenant.GetNamespaceRuleBodies(t.Context(), reader, scheme, ns.Name, tnt)
			require.ErrorContains(t, err, "rules unavailable")
		})
	}
}

func BenchmarkNamespaceRuleBodiesStatus(b *testing.B) {
	for _, state := range []string{"current", "pending", "stale"} {
		b.Run(state, func(b *testing.B) {
			reader, scheme, tnt, ns, _ := namespaceRuleStatusFixture(b, state, true, "a")
			b.ReportAllocs()
			for b.Loop() {
				_, err := tenant.GetNamespaceRuleBodies(b.Context(), reader, scheme, ns.Name, tnt)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(reader.gets)/float64(b.N), "gets/op")
		})
	}
}
