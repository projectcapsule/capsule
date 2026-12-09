// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package defaults

import (
	"encoding/json"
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
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
)

func TestStorageRulesPendingStatusDefaultOrder(t *testing.T) {
	for _, state := range []string{"pending", "stale"} {
		for _, legacyFirst := range []bool{true, false} {
			name := "rules-first"
			if legacyFirst {
				name = "legacy-first"
			}
			t.Run(state+"/"+name, func(t *testing.T) {
				c, ns := storageRuleFixture(t, rules.MutationActionMerge, true, 2)
				status := &capsule.RuleStatus{}
				key := client.ObjectKey{Namespace: ns, Name: meta.NameForManagedRuleStatus()}
				require.NoError(t, c.Get(t.Context(), key, status))
				status.Spec = status.Status.Rules
				status.Generation = 2
				status.Status.ObservedGeneration = 1
				if state == "pending" {
					status.Status.Rules = nil
				} else {
					status.Status.Rules = []*rules.NamespaceRuleBodyNamespace{{Enforce: &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeAllow}}}
				}
				require.NoError(t, c.Update(t.Context(), status))
				require.NoError(t, c.Get(t.Context(), key, status))
				require.NotEqual(t, status.Generation, status.Status.ObservedGeneration)
				legacy := Handler(nil, nil, nil)
				modern := rulesmutation.Register(nil, nil).GetHandlers()[0]
				chain := []handlers.Handler{modern, legacy}
				if legacyFirst {
					chain = []handlers.Handler{legacy, modern}
				}
				req := pvcRequest(t, admissionv1.Create, ns, nil)
				req.Kind = metav1.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
				decoder := admission.NewDecoder(c.Scheme())
				for range 2 {
					for _, handler := range chain {
						response := handler.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), req)
						if response == nil {
							continue
						}
						require.True(t, response.Allowed, "%v", response.Result)
						raw, err := json.Marshal(response.Patches)
						require.NoError(t, err)
						if len(response.Patches) > 0 {
							patch, e := jsonpatch.DecodePatch(raw)
							require.NoError(t, e)
							req.Object.Raw, err = patch.Apply(req.Object.Raw)
							require.NoError(t, err)
						}
					}
				}
				var claim corev1.PersistentVolumeClaim
				require.NoError(t, json.Unmarshal(req.Object.Raw, &claim))
				require.NotNil(t, claim.Spec.StorageClassName)
				require.Equal(t, "solar-silver", *claim.Spec.StorageClassName, "pending RuleStatus must not make the legacy default win")
			})
		}
	}

}

func TestStorageRulesCachedTenantMustNotHideCurrentProfile(t *testing.T) {
	c, ns := storageRuleFixture(t, rules.MutationActionMerge, true, 2)
	cached := &capsule.Tenant{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "solar"}, cached))
	cached.Spec.Rules = nil
	req := pvcRequest(t, admissionv1.Create, ns, nil)
	configured, err := classRules(t.Context(), req, c, ns, cached, classRuleOptions{reader: c})
	require.NoError(t, err)
	require.True(t, configured.storage, "a stale cached Tenant must not hide the current namespace class mutation profile")
}

func BenchmarkStorageLegacyDefaultFreshness(b *testing.B) {
	for _, state := range []string{"legacy", "pending"} {
		b.Run(state, func(b *testing.B) {
			c, ns := storageRuleFixture(b, rules.MutationActionMerge, true, 1)
			if state == "legacy" {
				tnt := &capsule.Tenant{}
				require.NoError(b, c.Get(b.Context(), client.ObjectKey{Name: "solar"}, tnt))
				tnt.Spec.Rules = nil
				require.NoError(b, c.Update(b.Context(), tnt))
				status := &capsule.RuleStatus{}
				key := client.ObjectKey{Namespace: ns, Name: meta.NameForManagedRuleStatus()}
				require.NoError(b, c.Get(b.Context(), key, status))
				status.Status.Rules = nil
				require.NoError(b, c.Update(b.Context(), status))
			} else {
				status := &capsule.RuleStatus{}
				require.NoError(b, c.Get(b.Context(), client.ObjectKey{Namespace: ns, Name: meta.NameForManagedRuleStatus()}, status))
				status.Generation = 2
				status.Status.ObservedGeneration = 1
				status.Status.Rules = nil
				require.NoError(b, c.Update(b.Context(), status))
			}
			req := pvcRequest(b, admissionv1.Create, ns, nil)
			call := Handler(nil, nil, nil).OnCreate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())
			c.gets.Store(0)
			c.lists.Store(0)
			b.ReportAllocs()
			for b.Loop() {
				response := call(b.Context(), req)
				if response == nil || !response.Allowed {
					b.Fatalf("unexpected denial: %v", response)
				}
			}
			b.ReportMetric(float64(c.gets.Load())/float64(b.N), "gets/op")
			b.ReportMetric(float64(c.lists.Load())/float64(b.N), "indexed-lists/op")
		})
	}
}

func TestStorageRuleRemovalDefaultOrder(t *testing.T) {
	for _, state := range []string{"awaiting projection", "pending status", "converged", "missing status"} {
		for _, input := range []struct {
			name  string
			class *string
		}{{"missing", nil}, {"native default", new("standard")}, {"explicit", new("solar-silver")}, {"empty", new("")}} {
			for _, legacyFirst := range []bool{true, false} {
				order := "rules-first"
				if legacyFirst {
					order = "legacy-first"
				}
				t.Run(state+"/"+input.name+"/"+order, func(t *testing.T) {
					c, ns := storageRuleFixture(t, rules.MutationActionMerge, true, 2)
					tnt := &capsule.Tenant{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "solar"}, tnt))
					tnt.Spec.Rules = nil
					require.NoError(t, c.Update(t.Context(), tnt))
					status := &capsule.RuleStatus{}
					key := client.ObjectKey{Namespace: ns, Name: meta.NameForManagedRuleStatus()}
					require.NoError(t, c.Get(t.Context(), key, status))
					status.Spec = status.Status.Rules
					status.Generation = 2
					status.Status.ObservedGeneration = 2
					switch state {
					case "pending status":
						status.Spec = nil
						status.Generation = 3
					case "converged":
						status.Spec = nil
						status.Status.Rules = nil
					}
					if state == "missing status" {
						require.NoError(t, c.Delete(t.Context(), status))
					} else {
						require.NoError(t, c.Update(t.Context(), status))
					}
					legacy := Handler(nil, nil, nil)
					modern := rulesmutation.Register(nil, nil).GetHandlers()[0]
					chain := []handlers.Handler{modern, legacy}
					if legacyFirst {
						chain = []handlers.Handler{legacy, modern}
					}
					req := pvcRequest(t, admissionv1.Create, ns, input.class)
					req.Kind = metav1.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
					decoder := admission.NewDecoder(c.Scheme())
					for range 2 {
						for _, handler := range chain {
							response := handler.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), req)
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
					want := "solar-gold"
					if input.class != nil {
						want = *input.class
						if want == "standard" && state != "awaiting projection" {
							want = "solar-gold"
						}
					} else if state == "awaiting projection" {
						want = "solar-silver"
					}
					var claim corev1.PersistentVolumeClaim
					require.NoError(t, json.Unmarshal(req.Object.Raw, &claim))
					require.NotNil(t, claim.Spec.StorageClassName)
					require.Equal(t, want, *claim.Spec.StorageClassName, "both webhooks must use the same effective namespace profile after rule removal")
				})
			}
		}
	}
}
