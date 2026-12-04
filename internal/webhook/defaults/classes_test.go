// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package defaults

import (
	"encoding/json"
	"fmt"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	rulesmutation "github.com/projectcapsule/capsule/internal/webhook/rules/generic/mutation"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
)

func classDefaultFixture(tb testing.TB, family string, action rules.MutationAction, selected bool, tenants int) (*storageCountingClient, admission.Request, string) {
	tb.Helper()
	tnt := storageTenant("solar", nil, "solar-prod")
	allowed := &api.DefaultAllowedListSpec{Default: "legacy"}
	mutation := rules.NamespaceRuleMutation{Action: action}
	gvk, resource, field := metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}, "pods", ""
	switch family {
	case "priority":
		tnt.Spec.PriorityClasses = allowed
		mutation.Workloads.Classes.Priority = "profile"
		field = "priorityClassName"
	case "runtime":
		tnt.Spec.RuntimeClasses = allowed
		mutation.Workloads.Classes.Runtime = "profile"
		field = "runtimeClassName"
	case "ingress":
		tnt.Spec.IngressOptions.AllowedClasses = allowed
		mutation.Ingress.Classes.Ingress = "profile"
		gvk = metav1.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"}
		resource, field = "ingresses", "ingressClassName"
	case "gateway":
		tnt.Spec.GatewayOptions.AllowedClasses = allowed
		mutation.Ingress.Classes.Gateway = "profile"
		gvk = metav1.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "Gateway"}
		resource, field = "gateways", "gatewayClassName"
	default:
		tb.Fatal(family)
	}
	body := &rules.NamespaceRuleBodyNamespace{Mutate: []rules.NamespaceRuleMutation{mutation}}
	tnt.Spec.Rules = []*rules.NamespaceRuleBodyTenant{{NamespaceRuleBodyNamespace: body}}
	ns := &corev1.Namespace{Name: "solar-prod", Labels: map[string]string{meta.TenantLabel: tnt.Name}, OwnerReferences: []metav1.OwnerReference{{APIVersion: capsule.GroupVersion.String(), Kind: "Tenant", Name: tnt.Name, UID: tnt.UID}}}
	status := &capsule.RuleStatus{Name: meta.NameForManagedRuleStatus(), Namespace: ns.Name}
	if selected {
		status.Status.Rules = []*rules.NamespaceRuleBodyNamespace{body}
	}
	scheme := storageScheme(tb)
	for _, add := range []func(*runtime.Scheme) error{nodev1.AddToScheme, schedulingv1.AddToScheme, networkingv1.AddToScheme, gatewayv1.Install} {
		require.NoError(tb, add(scheme))
	}
	objects := []client.Object{tnt, ns, status}
	for _, name := range []string{"legacy", "profile", "native"} {
		objects = append(objects, &schedulingv1.PriorityClass{Name: name, Value: 10, GlobalDefault: name == "native", PreemptionPolicy: new(corev1.PreemptLowerPriority)}, &nodev1.RuntimeClass{Name: name, Handler: "runc"}, &networkingv1.IngressClass{Name: name, Annotations: map[string]string{"ingressclass.kubernetes.io/is-default-class": fmt.Sprint(name == "native")}}, &gatewayv1.GatewayClass{Name: name})
	}
	for i := 1; i < tenants; i++ {
		objects = append(objects, storageTenant(fmt.Sprintf("other-%d", i), nil, fmt.Sprintf("other-%d", i)))
	}
	c := newStorageClient(tb, scheme, nil, objects...)
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": gvk.Group + "/" + gvk.Version, "kind": gvk.Kind, "metadata": map[string]any{"name": "sample", "namespace": ns.Name}, "spec": map[string]any{}}}
	if gvk.Group == "" {
		obj.SetAPIVersion(gvk.Version)
	}
	raw, err := json.Marshal(obj)
	require.NoError(tb, err)
	return c, admission.Request{Kind: gvk, Resource: metav1.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: resource}, Namespace: ns.Name, Name: "sample", Operation: admissionv1.Create, Object: runtime.RawExtension{Raw: raw}}, field
}

func applyClassDefaultResponse(tb testing.TB, req admission.Request, response *admission.Response) admission.Request {
	tb.Helper()
	if response == nil {
		return req
	}
	require.True(tb, response.Allowed, "%v", response.Result)
	if len(response.Patches) == 0 {
		return req
	}
	raw, err := json.Marshal(response.Patches)
	require.NoError(tb, err)
	patch, err := jsonpatch.DecodePatch(raw)
	require.NoError(tb, err)
	req.Object.Raw, err = patch.Apply(req.Object.Raw)
	require.NoError(tb, err)
	return req
}

func TestClassDefaultsConvergeInEitherWebhookOrder(t *testing.T) {
	for _, family := range []string{"priority", "runtime", "ingress", "gateway"} {
		for _, input := range []string{"", "native", "legacy"} {
			for _, selected := range []bool{false, true} {
				for _, action := range []rules.MutationAction{rules.MutationActionMerge, rules.MutationActionReplace} {
					for _, order := range []string{"legacy-first", "rules-first"} {
						for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
							if operation == admissionv1.Update && (family == "priority" || family == "runtime") {
								continue
							}
							t.Run(fmt.Sprintf("%s/%s/selected=%t/%s/%s", family, input, selected, action, order+"/"+string(operation)), func(t *testing.T) {
								c, req, field := classDefaultFixture(t, family, action, selected, 2)
								obj := &unstructured.Unstructured{}
								require.NoError(t, json.Unmarshal(req.Object.Raw, obj))
								if input != "" {
									require.NoError(t, unstructured.SetNestedField(obj.Object, input, "spec", field))
								}
								if family == "priority" && input != "" {
									require.NoError(t, unstructured.SetNestedField(obj.Object, int64(10), "spec", "priority"))
									require.NoError(t, unstructured.SetNestedField(obj.Object, string(corev1.PreemptLowerPriority), "spec", "preemptionPolicy"))
								}
								var err error
								req.Object.Raw, err = json.Marshal(obj)
								require.NoError(t, err)
								req.Operation = operation
								req.OldObject.Raw = append([]byte(nil), req.Object.Raw...)
								legacy, modern := Handler(nil, version.MustParseSemantic("v1.37.0"), nil), rulesmutation.Register(nil, nil).GetHandlers()[0]
								chain := []handlers.Handler{legacy, modern}
								if order == "rules-first" {
									chain = []handlers.Handler{modern, legacy}
								}
								for range 2 {
									for _, h := range chain {
										call := h.OnCreate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())
										if operation == admissionv1.Update {
											call = h.OnUpdate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())
										}
										req = applyClassDefaultResponse(t, req, call(t.Context(), req))
									}
								}
								var out unstructured.Unstructured
								require.NoError(t, json.Unmarshal(req.Object.Raw, &out))
								name, _, err := unstructured.NestedString(out.Object, "spec", field)
								require.NoError(t, err)
								want := input
								if selected {
									if input == "" || action == rules.MutationActionReplace {
										want = "profile"
									}
								} else if input == "" || (input == "native" && (family == "priority" || family == "ingress")) {
									want = "legacy"
								}
								require.Equal(t, want, name)
							})
						}
					}
				}
			}
		}
	}
}

func TestPodClassDefaultFamiliesAreIndependent(t *testing.T) {
	for _, family := range []string{"priority", "runtime"} {
		t.Run(family, func(t *testing.T) {
			c, req, field := classDefaultFixture(t, family, rules.MutationActionMerge, true, 2)
			tenant := &capsule.Tenant{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "solar"}, tenant))
			other := "priorityClassName"
			if family == "priority" {
				tenant.Spec.RuntimeClasses = &api.DefaultAllowedListSpec{Default: "legacy"}
				other = "runtimeClassName"
			} else {
				tenant.Spec.PriorityClasses = &api.DefaultAllowedListSpec{Default: "legacy"}
			}
			require.NoError(t, c.Update(t.Context(), tenant))
			c.gets.Store(0)
			response := Handler(nil, nil, nil).OnCreate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())(t.Context(), req)
			req = applyClassDefaultResponse(t, req, response)
			obj := &unstructured.Unstructured{}
			require.NoError(t, json.Unmarshal(req.Object.Raw, obj))
			value, _, err := unstructured.NestedString(obj.Object, "spec", other)
			require.NoError(t, err)
			require.Equal(t, "legacy", value)
			_, found, err := unstructured.NestedString(obj.Object, "spec", field)
			require.NoError(t, err)
			require.False(t, found)
			expected := int64(3)
			if family == "runtime" {
				expected++
			}
			require.Equal(t, expected, c.gets.Load(), "one profile resolution for both Pod class families")
		})
	}
}

func BenchmarkClassLegacyRulePrecedence(b *testing.B) {
	for _, family := range []string{"priority", "runtime", "ingress", "gateway"} {
		for _, tenants := range []int{1, 100} {
			for _, selected := range []bool{false, true} {
				b.Run(fmt.Sprintf("%s/tenants=%d/selected=%t", family, tenants, selected), func(b *testing.B) {
					c, req, _ := classDefaultFixture(b, family, rules.MutationActionMerge, selected, tenants)
					h := Handler(nil, version.MustParseSemantic("v1.37.0"), nil).OnCreate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())
					b.ReportAllocs()
					for b.Loop() {
						response := h(b.Context(), req)
						if response == nil || !response.Allowed {
							b.Fatalf("unexpected response: %v", response)
						}
					}
					b.ReportMetric(float64(c.gets.Load())/float64(b.N), "gets/op")
					b.ReportMetric(float64(c.lists.Load())/float64(b.N), "indexed-lists/op")
				})
			}
		}
	}
}

func TestClassDefaultProfileReadsAreSkippedWhenIrrelevant(t *testing.T) {
	for _, family := range []string{"priority", "runtime", "ingress", "gateway"} {
		t.Run(family, func(t *testing.T) {
			c, req, _ := classDefaultFixture(t, family, rules.MutationActionMerge, true, 2)
			tnt := &capsule.Tenant{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "solar"}, tnt))
			tnt.Spec.PriorityClasses, tnt.Spec.RuntimeClasses = nil, nil
			tnt.Spec.IngressOptions.AllowedClasses, tnt.Spec.GatewayOptions.AllowedClasses = nil, nil
			require.NoError(t, c.Update(t.Context(), tnt))
			c.gets.Store(0)
			c.lists.Store(0)
			response := Handler(nil, version.MustParseSemantic("v1.37.0"), nil).OnCreate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())(t.Context(), req)
			require.NotNil(t, response)
			require.True(t, response.Allowed)
			require.Empty(t, response.Patches)
			require.Zero(t, c.gets.Load())
			require.EqualValues(t, 1, c.lists.Load())
		})
	}
	for _, input := range []string{"", "native"} {
		t.Run("runtime explicit/"+input, func(t *testing.T) {
			c, req, field := classDefaultFixture(t, "runtime", rules.MutationActionMerge, true, 2)
			obj := &unstructured.Unstructured{}
			require.NoError(t, json.Unmarshal(req.Object.Raw, obj))
			require.NoError(t, unstructured.SetNestedField(obj.Object, input, "spec", field))
			var err error
			req.Object.Raw, err = json.Marshal(obj)
			require.NoError(t, err)
			c.gets.Store(0)
			c.lists.Store(0)
			response := Handler(nil, nil, nil).OnCreate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())(t.Context(), req)
			require.NotNil(t, response)
			require.True(t, response.Allowed)
			require.Empty(t, response.Patches)
			require.Zero(t, c.gets.Load())
			require.EqualValues(t, 1, c.lists.Load())
		})
	}
}

func BenchmarkIngressClassLegacyRuleUpdate(b *testing.B) {
	for _, family := range []string{"ingress", "gateway"} {
		for _, selected := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/selected=%t", family, selected), func(b *testing.B) {
				c, req, _ := classDefaultFixture(b, family, rules.MutationActionMerge, selected, 1)
				req.Operation = admissionv1.Update
				req.OldObject.Raw = append([]byte(nil), req.Object.Raw...)
				call := Handler(nil, version.MustParseSemantic("v1.37.0"), nil).OnUpdate(c, c, admission.NewDecoder(c.Scheme()), events.NewDiscardRecorder())
				b.ReportAllocs()
				for b.Loop() {
					response := call(b.Context(), req)
					if response == nil || !response.Allowed {
						b.Fatalf("unexpected response: %v", response)
					}
				}
				b.ReportMetric(float64(c.gets.Load())/float64(b.N), "gets/op")
				b.ReportMetric(float64(c.lists.Load())/float64(b.N), "indexed-lists/op")
			})
		}
	}
}
