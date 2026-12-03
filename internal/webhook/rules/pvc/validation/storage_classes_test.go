// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/projectcapsule/capsule/internal/cache"
	genericvalidation "github.com/projectcapsule/capsule/internal/webhook/rules/generic/validation"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	webhookutils "github.com/projectcapsule/capsule/pkg/runtime/webhook/utils"
)

func storageRule(action rules.ActionType, matches ...rules.ClassMatch) *rules.NamespaceRuleBodyNamespace {
	return &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Action: action, Storage: rules.NamespaceRuleEnforceStorageBody{Classes: rules.StorageClassEnforcement{Storage: matches}}}}
}

type storageReader struct {
	client.Reader
	reads   atomic.Int64
	failure error
}

func (r *storageReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*storagev1.StorageClass); ok {
		r.reads.Add(1)
		if r.failure != nil {
			return r.failure
		}
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}
func addStorageClasses(tb testing.TB, c client.Client) {
	tb.Helper()
	for _, name := range []string{"gold", "silver", "bronze"} {
		tier := "internal"
		if name == "gold" {
			tier = "customer"
		}
		require.NoError(tb, c.Create(context.Background(), &storagev1.StorageClass{Name: name, Labels: map[string]string{"env": tier}, Provisioner: "kubernetes.io/no-provisioner"}))
	}
}

func TestStorageClassEnforcement(t *testing.T) {
	names := rules.ClassMatch{Exact: []string{"gold"}}
	selector := rules.ClassMatch{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "customer"}}}
	for _, tc := range []struct {
		name    string
		class   *string
		body    *rules.NamespaceRuleBodyNamespace
		denied  string
		reads   int
		failure error
	}{
		{name: "exact", class: new("gold"), body: storageRule(rules.ActionTypeAllow, names)},
		{name: "unmatched allow", class: new("bronze"), body: storageRule(rules.ActionTypeAllow, names), denied: "not allowed"},
		{name: "deny", class: new("gold"), body: storageRule(rules.ActionTypeDeny, names), denied: "denied"},
		{name: "selector", class: new("gold"), body: storageRule(rules.ActionTypeAllow, selector), reads: 1},
		{name: "explicit all selector", class: new("bronze"), body: storageRule(rules.ActionTypeAllow, rules.ClassMatch{Selector: &metav1.LabelSelector{}}), reads: 1},
		{name: "unknown selector reference", class: new("missing"), body: storageRule(rules.ActionTypeDeny, selector), reads: 1, denied: "cannot be resolved"},
		{name: "read error", class: new("gold"), body: storageRule(rules.ActionTypeAllow, selector), reads: 1, denied: "storage unavailable", failure: errors.New("storage unavailable")},
		{name: "name avoids unnecessary read", class: new("gold"), body: storageRule(rules.ActionTypeAllow, selector, names), failure: errors.New("must not read")},
		{name: "negated name", class: new("bronze"), body: storageRule(rules.ActionTypeDeny, rules.ClassMatch{Exact: []string{"gold"}, Negate: true}), denied: "denied"},
		{name: "no class opt out", class: new(""), body: storageRule(rules.ActionTypeAllow, names)},
		{name: "nil cannot defer to controller", body: storageRule(rules.ActionTypeAllow, names), denied: "storage class is required"},
		{name: "audit nil", body: storageRule(rules.ActionTypeAudit, names)},
		{name: "audit unknown selector", class: new("missing"), body: storageRule(rules.ActionTypeAudit, selector), reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, decoder := singleClassProfile(t, tc.body)
			addStorageClasses(t, c)
			reader := &storageReader{Reader: c, failure: tc.failure}
			obj := newClaim("tenant-a", nil, func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = tc.class })
			original := obj.DeepCopy()
			req := claimRequest(t, obj, nil)
			response := StorageClassHandler(nil, cache.NewRegexCache(), cache.NewLabelSelectorCache(), nil).OnCreate(c, reader, decoder, events.NewDiscardRecorder())(t.Context(), req)
			require.EqualValues(t, tc.reads, reader.reads.Load())
			if tc.denied != "" {
				require.NotNil(t, response)
				require.False(t, response.Allowed)
				require.Contains(t, response.Result.Message, tc.denied)
			} else if response != nil {
				require.True(t, response.Allowed, "%v", response.Result)
			}
			require.Equal(t, original, obj)
		})
	}
}

func TestStorageClassIdentityTemplatesAndUpdates(t *testing.T) {
	a := storageRule(rules.ActionTypeAllow, rules.ClassMatch{Exact: []string{"gold"}})
	b := storageRule(rules.ActionTypeAllow, rules.ClassMatch{Exact: []string{"silver"}})
	c, decoder := classFixture(t, classProfile{tenant: "a", namespace: "a", rules: []*rules.NamespaceRuleBodyNamespace{a}, status: true}, classProfile{tenant: "b", namespace: "b", rules: []*rules.NamespaceRuleBodyNamespace{b}, status: true})
	h := StorageClassHandler(nil, cache.NewRegexCache(), cache.NewLabelSelectorCache(), nil)
	for _, namespace := range []string{"a", "b"} {
		obj := newClaim(namespace, nil, func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = new("gold") })
		resp := h.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), claimRequest(t, obj, nil))
		if namespace == "a" {
			require.Nil(t, resp)
		} else {
			require.NotNil(t, resp)
			require.Contains(t, resp.Result.Message, "not allowed")
		}
	}
	for _, kind := range templateKinds {
		t.Run(kind, func(t *testing.T) {
			volume := ephemeralClaim("data", nil)
			volume.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName = new("bronze")
			obj := workload(kind, "a", volume)
			req := objectRequest(t, obj, nil)
			resp := h.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), req)
			require.NotNil(t, resp)
			require.Contains(t, resp.Result.Message, "storageClassName")
		})
	}
	obj := newClaim("a", nil, func(c *corev1.PersistentVolumeClaim) {
		c.Spec.StorageClassName = new("gold")
		c.Annotations = map[string]string{corev1.BetaStorageClassAnnotation: "bronze"}
	})
	resp := h.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), claimRequest(t, obj, nil))
	require.NotNil(t, resp)
	require.Contains(t, resp.Result.Message, "legacy annotation")
	old := newClaim("a", nil, func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = nil })
	current := old.DeepCopy()
	current.Spec.StorageClassName = new("bronze")
	resp = h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), claimRequest(t, current, old))
	require.NotNil(t, resp)
	require.Contains(t, resp.Result.Message, "not allowed")
	for _, req := range []admission.Request{claimRequest(t, current, current), func() admission.Request { r := claimRequest(t, current, old); r.SubResource = "status"; return r }(), func() admission.Request {
		r := claimRequest(t, current, nil)
		r.Operation = admissionv1.Delete
		return r
	}()} {
		c.gets.Store(0)
		require.Nil(t, h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), req))
		require.Zero(t, c.gets.Load())
	}
}

func BenchmarkStorageClassAdmission(b *testing.B) {
	for _, tenants := range []int{1, 100} {
		for _, mode := range []string{"allow", "deny", "selector", "skip"} {
			b.Run(fmt.Sprintf("tenants=%d/%s", tenants, mode), func(b *testing.B) {
				profiles := make([]classProfile, tenants)
				body := storageRule(rules.ActionTypeAllow, rules.ClassMatch{Exact: []string{"gold"}})
				if mode == "selector" {
					body = storageRule(rules.ActionTypeAllow, customerClasses)
				}
				for i := range profiles {
					profiles[i] = classProfile{tenant: fmt.Sprintf("tenant-%d", i), namespace: fmt.Sprintf("tenant-%d", i), rules: []*rules.NamespaceRuleBodyNamespace{body}, status: true}
				}
				c, decoder := classFixture(b, profiles...)
				addStorageClasses(b, c)
				reader := &storageReader{Reader: c}
				name := "gold"
				if mode == "deny" {
					name = "bronze"
				}
				obj := newClaim("tenant-0", nil, func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = new(name) })
				req := claimRequest(b, obj, nil)
				if mode == "skip" {
					req.SubResource = "status"
				}
				h := StorageClassHandler(nil, cache.NewRegexCache(), cache.NewLabelSelectorCache(), nil).OnCreate(c, reader, decoder, events.NewDiscardRecorder())
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					resp := h(b.Context(), req)
					if mode == "deny" {
						if resp == nil || resp.Allowed {
							b.Fatal("expected quota-independent class denial")
						}
					} else if resp != nil && !resp.Allowed {
						b.Fatal(resp.Result)
					}
				}
				b.ReportMetric(float64(reader.reads.Load())/float64(b.N), "class-reads/op")
			})
		}
	}
}

func TestStorageClassRepeatedTemplateReadsAndAudience(t *testing.T) {
	body := storageRule(rules.ActionTypeAllow, customerClasses)
	body.Audience = []rules.Audience{{Kind: rules.AudienceKindUser, Name: "alice"}}
	c, decoder := singleClassProfile(t, body)
	addStorageClasses(t, c)
	reader := &storageReader{Reader: c}
	first, second := ephemeralClaim("first", nil), ephemeralClaim("second", nil)
	first.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName = new("gold")
	second.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName = new("gold")
	obj := workload("Pod", "tenant-a", first, second)
	req := objectRequest(t, obj, nil)
	h := StorageClassHandler(nil, cache.NewRegexCache(), cache.NewLabelSelectorCache(), nil)
	req.UserInfo.Username = "alice"
	require.Nil(t, h.OnCreate(c, reader, decoder, events.NewDiscardRecorder())(t.Context(), req))
	require.EqualValues(t, 1, reader.reads.Load(), "repeated references share one authoritative read")
	req.UserInfo.Username = "other"
	reader.reads.Store(0)
	require.Nil(t, h.OnCreate(c, reader, decoder, events.NewDiscardRecorder())(t.Context(), req))
	require.Zero(t, reader.reads.Load(), "excluded audiences do not read class objects")
}

func TestStorageClassComposedChainReusesRequestReads(t *testing.T) {
	for _, selector := range []bool{false, true} {
		t.Run(fmt.Sprint(selector), func(t *testing.T) {
			match := rules.ClassMatch{Exact: []string{"gold"}}
			if selector {
				match = customerClasses
			}
			c, decoder := singleClassProfile(t, storageRule(rules.ActionTypeAllow, match))
			addStorageClasses(t, c)
			c.gets.Store(0)
			req := claimRequest(t, newClaim("tenant-a", nil, func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = new("gold") }), nil)
			reader := webhookutils.NewRequestCachingReader(c)
			chain := genericvalidation.Register(cache.NewRegexCache(), cache.NewLabelSelectorCache(), nil, nil, nil, StorageClassHandler(nil, cache.NewRegexCache(), cache.NewLabelSelectorCache(), nil)).GetHandlers()
			for _, handler := range chain {
				require.Nil(t, handler.OnCreate(c, reader, decoder, events.NewDiscardRecorder())(t.Context(), req), "successful class checks must continue the composed chain")
			}
			reads := int64(3)
			if selector {
				reads++
			}
			require.Equal(t, reads, c.gets.Load(), "class policy adds only the required class lookup")
		})
	}
}

func TestStorageClassEmptyLegacyAnnotationOptsOut(t *testing.T) {
	c, decoder := singleClassProfile(t, storageRule(rules.ActionTypeAllow, customerClasses))
	obj := newClaim("tenant-a", nil, func(c *corev1.PersistentVolumeClaim) {
		c.Spec.StorageClassName = nil
		c.Annotations = map[string]string{corev1.BetaStorageClassAnnotation: ""}
	})
	c.gets.Store(0)
	h := StorageClassHandler(nil, cache.NewRegexCache(), cache.NewLabelSelectorCache(), nil)
	require.Nil(t, h.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), claimRequest(t, obj, nil)))
	require.Zero(t, c.gets.Load(), "an explicit legacy opt-out skips all class and tenant reads")
}

func BenchmarkStorageClassAdmissionConcurrent(b *testing.B) {
	c, decoder := singleClassProfile(b, storageRule(rules.ActionTypeAllow, customerClasses))
	addStorageClasses(b, c)
	reader := &storageReader{Reader: c}
	obj := newClaim("tenant-a", nil, func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = new("gold") })
	req := claimRequest(b, obj, nil)
	h := StorageClassHandler(nil, cache.NewRegexCache(), cache.NewLabelSelectorCache(), nil).OnCreate(c, reader, decoder, events.NewDiscardRecorder())
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if response := h(b.Context(), req); response != nil {
				b.Error("unexpected class denial")
			}
		}
	})
	b.ReportMetric(float64(reader.reads.Load())/float64(b.N), "class-reads/op")
}
