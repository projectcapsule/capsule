// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
)

func claimClassLaunchFixture(tb testing.TB, family, kind string, profiles int, policy bool) (*classClient, admission.Decoder, handlers.Handler, client.Object) {
	tb.Helper()
	body := storageRule(rules.ActionTypeDeny, rules.ClassMatch{Exact: []string{"bronze"}})
	if family == "attributes" {
		body = denyClassNames("bronze")
	}
	body.Audience = []rules.Audience{{Kind: rules.AudienceKindUser, Name: "alice"}}
	body.Enforce.Conditions = []rules.AdmissionCondition{{Expression: "object.spec.replicas > 0"}}
	p := make([]classProfile, profiles)
	for i := range p {
		p[i] = classProfile{tenant: fmt.Sprintf("tenant-%d", i), namespace: fmt.Sprintf("tenant-%d", i), status: true}
		if policy {
			p[i].rules = []*rules.NamespaceRuleBodyNamespace{body}
		}
	}
	c, decoder := classFixture(tb, p...)
	compiler, err := cache.NewCELCache()
	require.NoError(tb, err)
	h := StorageClassHandler(nil, nil, nil, compiler)
	volume := ephemeralClaim("data", nil)
	volume.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName = new("bronze")
	if family == "attributes" {
		h = AttributeClassHandler(nil, nil, nil, compiler)
		volume.Ephemeral.VolumeClaimTemplate.Spec.VolumeAttributesClassName = new("bronze")
	}
	parent := workload(kind, "tenant-0", volume)
	// StatefulSet claim templates and generic ephemeral claims share launch handling.
	value, err := clientObjectMap(parent)
	require.NoError(tb, err)
	require.NoError(tb, unstructured.SetNestedField(value.Object, int64(0), "spec", "replicas"))
	require.NoError(tb, c.Create(tb.Context(), value))
	return c, decoder, h, value
}

func clientObjectMap(obj client.Object) (*unstructured.Unstructured, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	out := &unstructured.Unstructured{}
	err = json.Unmarshal(raw, &out.Object)
	return out, err
}

func claimScaleRequest(tb testing.TB, parent client.Object, old, replicas int32) admission.Request {
	tb.Helper()
	before := &autoscalingv1.Scale{APIVersion: "autoscaling/v1", Kind: "Scale", Name: parent.GetName(), Namespace: parent.GetNamespace(), UID: parent.GetUID(), Spec: autoscalingv1.ScaleSpec{Replicas: old}}
	after := before.DeepCopy()
	after.Spec.Replicas = replicas
	req := objectRequest(tb, after, before)
	resources := map[string]metav1.GroupVersionResource{
		"Deployment":            {Group: "apps", Version: "v1", Resource: "deployments"},
		"StatefulSet":           {Group: "apps", Version: "v1", Resource: "statefulsets"},
		"ReplicaSet":            {Group: "apps", Version: "v1", Resource: "replicasets"},
		"ReplicationController": {Version: "v1", Resource: "replicationcontrollers"},
	}
	req.Resource = resources[parent.GetObjectKind().GroupVersionKind().Kind]
	req.SubResource = "scale"
	return req
}

type claimParentReader struct {
	client.Reader
	reads   int
	failure error
}

func (r *claimParentReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*unstructured.Unstructured); ok {
		r.reads++
		if r.failure != nil {
			return r.failure
		}
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestClaimClassScaleLaunch(t *testing.T) {
	for _, family := range []string{"storage", "attributes"} {
		for _, kind := range []string{"StatefulSet", "Deployment", "ReplicaSet", "ReplicationController"} {
			for _, mode := range []string{"deny", "other audience", "scale down", "unchanged", "no policy", "parent missing", "recreated parent", "malformed"} {
				t.Run(family+"/"+kind+"/"+mode, func(t *testing.T) {
					c, decoder, h, parent := claimClassLaunchFixture(t, family, kind, 2, mode != "no policy")
					req := claimScaleRequest(t, parent, 0, 1)
					reader := &claimParentReader{Reader: c}
					var denied string
					switch mode {
					case "deny":
						denied = "denied by namespace rule"
					case "other audience":
						req.UserInfo.Username = "bob"
					case "scale down":
						req = claimScaleRequest(t, parent, 2, 1)
					case "unchanged":
						req = claimScaleRequest(t, parent, 1, 1)
					case "parent missing":
						reader.failure = errors.New("parent unavailable")
						denied = "parent unavailable"
					case "recreated parent":
						scale := &autoscalingv1.Scale{}
						require.NoError(t, json.Unmarshal(req.Object.Raw, scale))
						scale.UID = "recreated"
						req.Object.Raw, _ = json.Marshal(scale)
						denied = "scale parent changed"
					case "malformed":
						req.Object.Raw = []byte(`{"spec":{"replicas":"bad"}}`)
						denied = "decode"
					}
					c.gets.Store(0)
					response := h.OnUpdate(c, reader, decoder, events.NewDiscardRecorder())(t.Context(), req)
					if denied != "" {
						require.NotNil(t, response)
						require.False(t, response.Allowed)
						require.Contains(t, response.Result.Message, denied)
					} else {
						require.Nil(t, response)
					}
					if mode == "scale down" || mode == "unchanged" {
						require.Zero(t, c.gets.Load())
						require.Zero(t, reader.reads)
					}
					if mode == "no policy" || mode == "other audience" {
						require.Zero(t, reader.reads)
					}
					if mode == "deny" {
						require.Equal(t, 1, reader.reads)
						require.EqualValues(t, 4, c.gets.Load(), "one namespace, tenant, ruleset and parent read")
					}
					stored := &unstructured.Unstructured{}
					stored.SetGroupVersionKind(parent.GetObjectKind().GroupVersionKind())
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), stored))
					replicas, _, err := unstructured.NestedInt64(stored.Object, "spec", "replicas")
					require.NoError(t, err)
					require.Zero(t, replicas, "condition projection must not mutate shared state")
				})
			}
		}
	}
}

func BenchmarkClaimClassLaunch(b *testing.B) {
	for _, family := range []string{"storage", "attributes"} {
		for _, tenants := range []int{1, 100} {
			for _, templates := range []int{1, 16} {
				for _, mode := range []string{"deny", "allow", "audience", "skip", "no-policy", "update"} {
					b.Run(fmt.Sprintf("%s/tenants=%d/templates=%d/%s", family, tenants, templates, mode), func(b *testing.B) {
						c, decoder, h, parent := claimClassLaunchFixture(b, family, "StatefulSet", tenants, mode != "no-policy")
						projected := parent.(*unstructured.Unstructured)
						volumes := make([]any, templates)
						field := "storageClassName"
						if family == "attributes" {
							field = "volumeAttributesClassName"
						}
						class := "bronze"
						if mode == "allow" {
							class = "gold"
						}
						for i := range volumes {
							volumes[i] = map[string]any{"name": fmt.Sprintf("data-%d", i), "ephemeral": map[string]any{"volumeClaimTemplate": map[string]any{"spec": map[string]any{field: class}}}}
						}
						require.NoError(b, unstructured.SetNestedSlice(projected.Object, volumes, "spec", "template", "spec", "volumes"))
						require.NoError(b, c.Update(b.Context(), projected))
						req := claimScaleRequest(b, parent, 0, 1)
						if mode == "audience" {
							req.UserInfo.Username = "bob"
						}
						if mode == "skip" {
							req = claimScaleRequest(b, parent, 2, 1)
						}
						if mode == "update" {
							obj := projected.DeepCopy()
							require.NoError(b, unstructured.SetNestedField(obj.Object, int64(1), "spec", "replicas"))
							req = objectRequest(b, obj, parent)
						}
						call := h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())
						c.gets.Store(0)
						var denied int
						b.ReportAllocs()
						for b.Loop() {
							if response := call(b.Context(), req); response != nil && !response.Allowed {
								denied++
							}
						}
						b.ReportMetric(float64(c.gets.Load())/float64(b.N), "gets/op")
						b.ReportMetric(float64(denied)/float64(b.N), "denials/op")
					})
				}
			}
		}
	}
}

func BenchmarkClaimClassLaunchConcurrent(b *testing.B) {
	for _, family := range []string{"storage", "attributes"} {
		b.Run(family, func(b *testing.B) {
			c, decoder, h, parent := claimClassLaunchFixture(b, family, "StatefulSet", 100, true)
			req := claimScaleRequest(b, parent, 0, 1)
			call := h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())
			response := call(b.Context(), req)
			require.NotNil(b, response)
			require.False(b, response.Allowed)
			c.gets.Store(0)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					response := call(b.Context(), req)
					if response == nil || response.Allowed {
						b.Error("scale-up bypassed class enforcement")
					}
				}
			})
			b.ReportMetric(float64(c.gets.Load())/float64(b.N), "gets/op")
		})
	}
}
