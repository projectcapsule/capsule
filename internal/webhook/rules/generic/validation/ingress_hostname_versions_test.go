// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	webhookutils "github.com/projectcapsule/capsule/internal/webhook/utils"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
)

type gatewayHostnameFixture struct {
	client      client.Client
	handlers    []handlers.Handler
	decoder     admission.Decoder
	gets, lists atomic.Int64
}

func newGatewayHostnameFixture(tb testing.TB, tenants, ruleCount int) *gatewayHostnameFixture {
	tb.Helper()
	scheme := overlapScheme(tb)
	f := &gatewayHostnameFixture{decoder: admission.NewDecoder(scheme)}
	var objects []client.Object
	for i := range tenants {
		name := fmt.Sprintf("tenant-%d", i)
		tnt := &capsule.Tenant{Name: name, UID: types.UID(name)}
		ns := overlapNamespace(name, name+"-ns", true)
		status := &capsule.RuleStatus{Name: meta.NameForManagedRuleStatus(), Namespace: ns.Name}
		for range ruleCount {
			body := &rules.NamespaceRuleBodyNamespace{Audience: []rules.Audience{{Kind: rules.AudienceKindUser, Name: name + "-owner"}}, Enforce: &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeAllow, Ingress: rules.NamespaceRuleEnforceIngressBody{Types: []rules.IngressType{rules.IngressTypeGateway, rules.IngressTypeListenerSet, rules.IngressTypeHTTPRoute, rules.IngressTypeTLSRoute, rules.IngressTypeGRPCRoute}, Hostnames: []apiruntime.ExpressionMatch{{Exact: []string{name + ".example.com"}}}}}}
			tnt.Spec.Rules = append(tnt.Spec.Rules, &rules.NamespaceRuleBodyTenant{NamespaceRuleBodyNamespace: body.DeepCopy()})
			status.Status.Rules = append(status.Status.Rules, body)
		}
		objects = append(objects, tnt, ns, status)
	}
	f.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			f.gets.Add(1)
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			f.lists.Add(1)
			return c.List(ctx, list, opts...)
		},
	}).Build()
	cfg := configuration.NewCapsuleConfiguration(tb.Context(), f.client, f.client, nil, "capsule")
	f.handlers = Register(nil, nil, cfg, nil, nil).GetHandlers()
	return f
}

func gatewayHostnameRequest(tb testing.TB, tenant int, kind rules.IngressType, version, hostname string) admission.Request {
	tb.Helper()
	name := fmt.Sprintf("tenant-%d", tenant)
	spec := map[string]any{"hostnames": []any{hostname}, "rules": []any{map[string]any{"backendRefs": []any{map[string]any{"name": "app", "port": int64(8080)}}}}}
	if kind == rules.IngressTypeGateway || kind == rules.IngressTypeListenerSet {
		spec = map[string]any{"listeners": []any{map[string]any{"name": "http", "protocol": "HTTP", "port": int64(80), "hostname": hostname}}}
		if kind == rules.IngressTypeGateway {
			spec["gatewayClassName"] = "edge"
		}
	}
	obj := objectWithSpec(spec)
	obj.SetAPIVersion("gateway.networking.k8s.io/" + version)
	obj.SetKind(string(kind))
	obj.SetName("app")
	obj.SetNamespace(name + "-ns")
	raw, err := json.Marshal(obj)
	require.NoError(tb, err)
	return admission.Request{Operation: admissionv1.Create, Namespace: obj.GetNamespace(), Name: obj.GetName(), UserInfo: authenticationv1.UserInfo{Username: name + "-owner"}, Kind: metav1.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: version, Kind: string(kind)}, Resource: metav1.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: version, Resource: strings.ToLower(string(kind)) + "s"}, Object: runtime.RawExtension{Raw: raw}, OldObject: runtime.RawExtension{Raw: raw}}
}

func (f *gatewayHostnameFixture) admit(ctx context.Context, req admission.Request) *admission.Response {
	reader := webhookutils.NewRequestCachingReader(f.client)
	recorder := events.NewDiscardRecorder()
	for _, h := range f.handlers {
		handle := h.OnCreate(f.client, reader, f.decoder, recorder)
		if req.Operation == admissionv1.Update {
			handle = h.OnUpdate(f.client, reader, f.decoder, recorder)
		}
		if req.Operation == admissionv1.Delete {
			handle = h.OnDelete(f.client, reader, f.decoder, recorder)
		}
		if response := handle(ctx, req); response != nil {
			return response
		}
	}
	return nil
}

func TestGatewayHostnameAdmissionVersionParity(t *testing.T) {
	for _, kind := range []rules.IngressType{rules.IngressTypeHTTPRoute, rules.IngressTypeGRPCRoute, rules.IngressTypeTLSRoute, rules.IngressTypeListenerSet, rules.IngressTypeGateway} {
		for _, version := range []string{"v1", "v1beta1", "v1alpha2", "v1alpha3", "v2"} {
			for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
				for _, state := range []string{"allow", "deny-allow-list", "deny-rule", "missing", "malformed", "audit", "audience-skip", "status-skip", "no-rules", "pending-rules", "foreign-group"} {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", kind, version, operation, state), func(t *testing.T) {
						f := newGatewayHostnameFixture(t, 2, 1)
						req := gatewayHostnameRequest(t, 0, kind, version, "tenant-1.example.com")
						req.Operation = operation
						status := &capsule.RuleStatus{}
						require.NoError(t, f.client.Get(t.Context(), client.ObjectKey{Namespace: req.Namespace, Name: meta.NameForManagedRuleStatus()}, status))
						deny := true
						switch state {
						case "allow":
							req = gatewayHostnameRequest(t, 0, kind, version, "tenant-0.example.com")
							req.Operation = operation
							deny = false
						case "deny-rule":
							status.Status.Rules[0].Enforce.Action = rules.ActionTypeDeny
							status.Status.Rules[0].Enforce.Ingress.Hostnames = []apiruntime.ExpressionMatch{{Exact: []string{"tenant-1.example.com"}}}
						case "missing", "malformed":
							obj := &unstructured.Unstructured{}
							require.NoError(t, json.Unmarshal(req.Object.Raw, obj))
							if kind == rules.IngressTypeGateway || kind == rules.IngressTypeListenerSet {
								if state == "malformed" {
									require.NoError(t, unstructured.SetNestedField(obj.Object, "not-a-list", "spec", "listeners"))
								} else {
									require.NoError(t, unstructured.SetNestedSlice(obj.Object, []any{map[string]any{"name": "http", "port": int64(80), "protocol": "HTTP"}}, "spec", "listeners"))
								}
							} else if state == "malformed" {
								require.NoError(t, unstructured.SetNestedField(obj.Object, "not-a-list", "spec", "hostnames"))
							} else {
								unstructured.RemoveNestedField(obj.Object, "spec", "hostnames")
							}
							raw, err := json.Marshal(obj)
							require.NoError(t, err)
							req.Object.Raw = raw
						case "audit":
							status.Status.Rules[0].Enforce.Action = rules.ActionTypeAudit
							deny = false
						case "audience-skip":
							req.UserInfo.Username = "someone-else"
							deny = false
						case "status-skip":
							req.SubResource = "status"
							deny = false
						case "no-rules":
							status.Status.Rules = nil
							deny = false
						case "pending-rules":
							status.Generation = 2
							status.Status.ObservedGeneration = 1
							status.Status.Rules = nil
						case "foreign-group":
							req.Kind.Group = "example.com"
							req.Resource.Group = "example.com"
							deny = false
						}
						require.NoError(t, f.client.Update(t.Context(), status))
						before, err := json.Marshal(req)
						require.NoError(t, err)
						f.gets.Store(0)
						f.lists.Store(0)
						response := f.admit(t.Context(), req)
						if deny {
							require.NotNil(t, response, "served versions must reach hostname enforcement")
							require.False(t, response.Allowed)
							if state != "malformed" {
								require.Contains(t, response.Result.Message, "hostname")
							}
						} else {
							require.Nil(t, response, "successful checks must continue the handler chain")
						}
						if state == "status-skip" {
							require.Zero(t, f.gets.Load())
						} else {
							require.EqualValues(t, 3, f.gets.Load(), "hostname validation must reuse the request-local ownership/rules snapshots")
						}
						require.Zero(t, f.lists.Load())
						after, err := json.Marshal(req)
						require.NoError(t, err)
						require.Equal(t, string(before), string(after))
					})
				}
			}
		}
	}
}
