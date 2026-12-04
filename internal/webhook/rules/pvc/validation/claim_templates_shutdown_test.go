// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
)

func shutdownClassFixture(tb testing.TB, family, kind string, tenants int) (*classClient, admission.Decoder, handlers.Handler, *unstructured.Unstructured) {
	tb.Helper()
	body := storageRule(rules.ActionTypeDeny, rules.ClassMatch{Exact: []string{"bronze"}})
	h := StorageClassHandler(nil, nil, nil, nil)
	volume := ephemeralClaim("data", nil)
	volume.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName = new("bronze")
	if family == "attributes" {
		body = denyClassNames("bronze")
		h = AttributeClassHandler(nil, nil, nil, nil)
		volume.Ephemeral.VolumeClaimTemplate.Spec.VolumeAttributesClassName = new("bronze")
	}
	profiles := make([]classProfile, tenants)
	for i := range profiles {
		profiles[i] = classProfile{tenant: fmt.Sprintf("tenant-%d", i), namespace: fmt.Sprintf("tenant-%d", i), status: true, rules: []*rules.NamespaceRuleBodyNamespace{body}}
	}
	c, decoder := classFixture(tb, profiles...)
	parent, err := clientObjectMap(workload(kind, "tenant-0", volume))
	require.NoError(tb, err)
	if kind == "CronJob" || kind == "Job" {
		require.NoError(tb, unstructured.SetNestedField(parent.Object, false, "spec", "suspend"))
	} else {
		require.NoError(tb, unstructured.SetNestedField(parent.Object, int64(2), "spec", "replicas"))
	}
	return c, decoder, h, parent
}

func stoppedClaimWorkload(tb testing.TB, parent *unstructured.Unstructured) *unstructured.Unstructured {
	tb.Helper()
	out := parent.DeepCopy()
	if parent.GetKind() == "CronJob" || parent.GetKind() == "Job" {
		require.NoError(tb, unstructured.SetNestedField(out.Object, true, "spec", "suspend"))
	} else {
		require.NoError(tb, unstructured.SetNestedField(out.Object, int64(0), "spec", "replicas"))
	}
	return out
}

func TestClaimClassShutdownOnlyUpdates(t *testing.T) {
	for _, family := range []string{"storage", "attributes"} {
		for _, kind := range []string{"StatefulSet", "Deployment", "ReplicaSet", "ReplicationController", "CronJob", "Job"} {
			for _, mode := range []string{"stop", "stop with metadata", "changed template", "changed large integer", "resume", "unchanged", "malformed old"} {
				t.Run(family+"/"+kind+"/"+mode, func(t *testing.T) {
					c, decoder, h, old := shutdownClassFixture(t, family, kind, 2)
					obj := stoppedClaimWorkload(t, old)
					switch mode {
					case "stop with metadata":
						obj.SetLabels(map[string]string{"review": "shutdown"})
					case "changed template":
						path := []string{"spec", "template", "metadata", "labels"}
						if kind == "CronJob" {
							path = []string{"spec", "jobTemplate", "spec", "template", "metadata", "labels"}
						}
						require.NoError(t, unstructured.SetNestedStringMap(obj.Object, map[string]string{"app": "db", "revision": "new"}, path...))
					case "changed large integer":
						path := []string{"spec", "template", "spec", "terminationGracePeriodSeconds"}
						if kind == "CronJob" {
							path = []string{"spec", "jobTemplate", "spec", "template", "spec", "terminationGracePeriodSeconds"}
						}
						require.NoError(t, unstructured.SetNestedField(old.Object, int64(1<<53), path...))
						require.NoError(t, unstructured.SetNestedField(obj.Object, int64(1<<53)+1, path...))
					case "resume":
						old, obj = obj, old
					case "unchanged":
						obj = old.DeepCopy()
					}
					before, after := old.DeepCopy(), obj.DeepCopy()
					req := objectRequest(t, obj, old)
					if mode == "malformed old" {
						req.OldObject.Raw = []byte(`{"spec":[]}`)
					}
					response := h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), req)
					if mode == "stop" || mode == "stop with metadata" {
						require.Nil(t, response)
						require.Zero(t, c.gets.Load(), "shutdown must skip before tenancy and class reads")
					} else {
						require.NotNil(t, response)
						require.False(t, response.Allowed)
						if mode != "malformed old" {
							require.Contains(t, response.Result.Message, "denied by namespace rule")
						}
					}
					require.Equal(t, before, old)
					require.Equal(t, after, obj)
				})
			}
		}
	}
}

func TestClaimClassPartialScaleDownRechecksTemplates(t *testing.T) {
	for _, family := range []string{"storage", "attributes"} {
		c, decoder, h, old := shutdownClassFixture(t, family, "StatefulSet", 2)
		obj := old.DeepCopy()
		require.NoError(t, unstructured.SetNestedField(obj.Object, int64(1), "spec", "replicas"))
		response := h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), objectRequest(t, obj, old))
		require.NotNil(t, response)
		require.False(t, response.Allowed)
		require.Contains(t, response.Result.Message, "denied by namespace rule")
	}
}

func BenchmarkClaimClassShutdown(b *testing.B) {
	for _, family := range []string{"storage", "attributes"} {
		for _, tenants := range []int{1, 100} {
			for _, templates := range []int{1, 16} {
				for _, kind := range []string{"StatefulSet", "CronJob", "Job"} {
					b.Run(fmt.Sprintf("%s/tenants=%d/templates=%d/%s", family, tenants, templates, kind), func(b *testing.B) {
						c, decoder, h, old := shutdownClassFixture(b, family, kind, tenants)
						path := []string{"spec", "template", "spec", "volumes"}
						if kind == "CronJob" {
							path = []string{"spec", "jobTemplate", "spec", "template", "spec", "volumes"}
						}
						base, _, err := unstructured.NestedSlice(old.Object, path...)
						require.NoError(b, err)
						volumes := make([]any, templates)
						for i := range volumes {
							item := maps.Clone(base[0].(map[string]any))
							item["name"] = fmt.Sprintf("data-%d", i)
							volumes[i] = item
						}
						require.NoError(b, unstructured.SetNestedSlice(old.Object, volumes, path...))
						req := objectRequest(b, stoppedClaimWorkload(b, old), old)
						req.Operation = admissionv1.Update
						call := h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())
						b.ReportAllocs()
						for b.Loop() {
							if response := call(b.Context(), req); response != nil {
								raw, _ := json.Marshal(response.Result)
								b.Fatalf("shutdown denied: %s", raw)
							}
						}
						b.ReportMetric(float64(c.gets.Load())/float64(b.N), "gets/op")
					})
				}
			}
		}
	}
}
