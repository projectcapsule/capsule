// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package defaults

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	rulesmutation "github.com/projectcapsule/capsule/internal/webhook/rules/generic/mutation"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
)

func storageRuleFixture(tb testing.TB, action rules.MutationAction, selected bool, tenants int) (*storageCountingClient, string) {
	tb.Helper()
	tnt := storageTenant("solar", &api.DefaultAllowedListSpec{Default: "solar-gold", Exact: []string{"standard", "solar-silver"}}, "solar-prod")
	tnt.UID = "solar"
	body := &rules.NamespaceRuleBodyNamespace{Mutate: []rules.NamespaceRuleMutation{{Action: action, Storage: rules.StorageMutation{Classes: rules.StorageClassMutation{Storage: "solar-silver"}}}}}
	tnt.Spec.Rules = []*rules.NamespaceRuleBodyTenant{{NamespaceRuleBodyNamespace: body}}
	ns := &corev1.Namespace{Name: "solar-prod", Labels: map[string]string{meta.TenantLabel: tnt.Name}, OwnerReferences: []metav1.OwnerReference{{APIVersion: capsule.GroupVersion.String(), Kind: "Tenant", Name: tnt.Name, UID: tnt.UID}}}
	status := &capsule.RuleStatus{Name: meta.NameForManagedRuleStatus(), Namespace: ns.Name}
	if selected {
		status.Status.Rules = []*rules.NamespaceRuleBodyNamespace{body}
	}
	objects := append([]client.Object{tnt, ns, status}, storageClasses()...)
	for i := 1; i < tenants; i++ {
		objects = append(objects, storageTenant(fmt.Sprintf("other-%d", i), nil, fmt.Sprintf("other-%d", i)))
	}
	return newStorageClient(tb, storageScheme(tb), nil, objects...), ns.Name
}

func TestStorageClassDefaultsAndRulesConvergeInEitherWebhookOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		action   rules.MutationAction
		input    *string
		selected bool
		want     string
	}{
		{"merge missing", rules.MutationActionMerge, nil, true, "solar-silver"},
		{"merge native default", rules.MutationActionMerge, new("standard"), true, "standard"},
		{"merge explicit", rules.MutationActionMerge, new("solar-gold"), true, "solar-gold"},
		{"merge explicit empty", rules.MutationActionMerge, new(""), true, ""},
		{"replace native default", rules.MutationActionReplace, new("standard"), true, "solar-silver"},
		{"non-selected missing", rules.MutationActionMerge, nil, false, "solar-gold"},
		{"non-selected native default", rules.MutationActionMerge, new("standard"), false, "solar-gold"},
	} {
		for _, order := range []string{"legacy-first", "rules-first"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				c, ns := storageRuleFixture(t, tc.action, tc.selected, 2)
				decoder := admission.NewDecoder(c.Scheme())
				legacy := Handler(nil, nil, nil)
				modern := rulesmutation.Register(nil, nil).GetHandlers()[0]
				chain := []handlers.Handler{legacy, modern}
				if order == "rules-first" {
					chain = []handlers.Handler{modern, legacy}
				}
				req := pvcRequest(t, admissionv1.Create, ns, tc.input)
				req.Kind = metav1.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
				for range 2 {
					for _, h := range chain {
						response := h.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), req)
						if response == nil {
							continue
						}
						require.True(t, response.Allowed, "%v", response.Result)
						if len(response.Patches) == 0 {
							continue
						}
						raw, err := json.Marshal(response.Patches)
						require.NoError(t, err)
						patch, err := jsonpatch.DecodePatch(raw)
						require.NoError(t, err)
						req.Object.Raw, err = patch.Apply(req.Object.Raw)
						require.NoError(t, err)
					}
				}
				var claim corev1.PersistentVolumeClaim
				require.NoError(t, json.Unmarshal(req.Object.Raw, &claim))
				require.Equal(t, new(tc.want), claim.Spec.StorageClassName)
			})
		}
	}
}

func BenchmarkStorageClassLegacyRulePrecedence(b *testing.B) {
	for _, tenants := range []int{1, 100} {
		for _, selected := range []bool{false, true} {
			b.Run(fmt.Sprintf("tenants=%d/selected=%t", tenants, selected), func(b *testing.B) {
				c, ns := storageRuleFixture(b, rules.MutationActionMerge, selected, tenants)
				req := pvcRequest(b, admissionv1.Create, ns, nil)
				decoder := admission.NewDecoder(c.Scheme())
				h := Handler(nil, nil, nil).OnCreate(c, c, decoder, events.NewDiscardRecorder())
				b.ReportAllocs()
				for b.Loop() {
					response := h(b.Context(), req)
					if response == nil || !response.Allowed || (len(response.Patches) == 0) != selected {
						b.Fatalf("unexpected result: %+v", response)
					}
				}
				b.ReportMetric(float64(c.gets.Load())/float64(b.N), "gets/op")
				b.ReportMetric(float64(c.lists.Load())/float64(b.N), "indexed-lists/op")
			})
		}
	}
}

func TestStorageRulePrecedenceReadsAndFailures(t *testing.T) {
	for _, failure := range []string{"", "namespace", "tenant", "rules", "ownership"} {
		t.Run(failure, func(t *testing.T) {
			c, ns := storageRuleFixture(t, rules.MutationActionMerge, true, 2)
			if failure == "ownership" {
				namespace := &corev1.Namespace{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: ns}, namespace))
				namespace.OwnerReferences[0].UID = "stale"
				require.NoError(t, c.Update(t.Context(), namespace))
			}
			reader := &storageRuleReader{Reader: c, failure: failure}

			c.gets.Store(0)
			c.lists.Store(0)
			req := pvcRequest(t, admissionv1.Create, ns, nil)
			response := Handler(nil, nil, nil).OnCreate(c, reader, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())(t.Context(), req)
			require.NotNil(t, response)
			if failure != "" {
				require.False(t, response.Allowed, "lookup failures and stale ownership cannot authorize a default")
				require.Empty(t, response.Patches)
				return
			}
			require.True(t, response.Allowed)
			require.Empty(t, response.Patches)
			require.EqualValues(t, 3, c.gets.Load(), "one namespace, tenant and effective profile read; no class read")
			require.EqualValues(t, 1, c.lists.Load(), "legacy lookup remains indexed")
		})
	}
}

type storageRuleReader struct {
	client.Reader
	failure string
}

func (r *storageRuleReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	var kind string
	switch obj.(type) {
	case *corev1.Namespace:
		kind = "namespace"
	case *capsule.Tenant:
		kind = "tenant"
	case *capsule.RuleStatus:
		kind = "rules"
	}
	if kind == r.failure && r.failure != "" {
		return errors.New("unavailable " + r.failure)
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestStorageRulePrecedenceUsesTheAudienceProfile(t *testing.T) {
	for _, excluded := range []bool{false, true} {
		t.Run(fmt.Sprint(excluded), func(t *testing.T) {
			c, ns := storageRuleFixture(t, rules.MutationActionMerge, true, 2)
			status := &capsule.RuleStatus{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: meta.NameForManagedRuleStatus()}, status))
			status.Status.Rules[0].Mutate[0].Conditions = []rules.AdmissionCondition{{Expression: "false"}}
			if excluded {
				status.Status.Rules[0].Audience = []rules.Audience{{Kind: rules.AudienceKindUser, Name: "bob"}}
			}
			require.NoError(t, c.Update(t.Context(), status))
			req := pvcRequest(t, admissionv1.Create, ns, nil)
			req.UserInfo.Username = "alice"
			response := Handler(nil, nil, nil).OnCreate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())(t.Context(), req)
			require.NotNil(t, response)
			require.True(t, response.Allowed)
			if excluded {
				require.Equal(t, new("solar-gold"), admittedClass(t, req, response), "an excluded rule cannot suppress the legacy default")
			} else {
				require.Empty(t, response.Patches, "the configured profile owns defaulting even when its mutation condition is false")
			}
		})
	}
}
