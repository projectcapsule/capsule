// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package mutation

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/pkg/api/rules"
)

func TestStorageClassMutations(t *testing.T) {
	for _, family := range []string{"storage", "attributes", "snapshot"} {
		for _, mode := range []string{"merge", "replace", "explicit", "empty", "condition-false", "pre-provisioned", "update"} {
			t.Run(family+"/"+mode, func(t *testing.T) {
				obj := claimObject(omitted{})
				field := "storageClassName"
				name := "gold"
				classes := rules.StorageClassMutation{}
				switch family {
				case "storage":
					classes.Storage = name
				case "attributes":
					classes.Attributes = name
					field = "volumeAttributesClassName"
				case "snapshot":
					classes.Snapshot = name
					field = "volumeSnapshotClassName"
					obj.SetAPIVersion("snapshot.storage.k8s.io/v1")
					obj.SetKind("VolumeSnapshot")
					require.NoError(t, unstructured.SetNestedField(obj.Object, "data", "spec", "source", "persistentVolumeClaimName"))
				}
				mutation := rules.NamespaceRuleMutation{Storage: rules.StorageMutation{Classes: classes}}
				expected := name
				switch mode {
				case "explicit":
					require.NoError(t, unstructured.SetNestedField(obj.Object, "silver", "spec", field))
					expected = "silver"
				case "empty":
					require.NoError(t, unstructured.SetNestedField(obj.Object, "", "spec", field))
					expected = ""
				case "replace":
					mutation.Action = rules.MutationActionReplace
					require.NoError(t, unstructured.SetNestedField(obj.Object, "silver", "spec", field))
				case "condition-false":
					mutation.Conditions = []rules.AdmissionCondition{{Expression: "false"}}
					expected = ""
				case "pre-provisioned":
					if family == "snapshot" {
						unstructured.RemoveNestedField(obj.Object, "spec", "source", "persistentVolumeClaimName")
						require.NoError(t, unstructured.SetNestedField(obj.Object, "content", "spec", "source", "volumeSnapshotContentName"))
						expected = ""
					}
				case "update":
					expected = ""
				}
				body := &rules.NamespaceRuleBodyNamespace{Mutate: []rules.NamespaceRuleMutation{mutation}}
				before := obj.DeepCopy()
				original := body.DeepCopy()
				compiler, err := cache.NewCELCache()
				require.NoError(t, err)
				handler := MetadataRules(compiler)
				req := listenerSetRequest(t, obj, admissionv1.Create, "")
				if mode == "update" {
					req.Operation = admissionv1.Update
					require.Nil(t, handler.OnUpdate(nil, nil, obj, obj, nil, nil, nil, []*rules.NamespaceRuleBodyNamespace{body})(t.Context(), req))
				} else {
					resp := handler.OnCreate(nil, nil, obj, nil, nil, nil, []*rules.NamespaceRuleBodyNamespace{body})(t.Context(), req)
					if resp != nil {
						require.True(t, resp.Allowed, "%v", resp.Result)
					}
				}
				value, _, err := unstructured.NestedString(obj.Object, "spec", field)
				require.NoError(t, err)
				require.Equal(t, expected, value)
				require.Equal(t, original, body)
				if mode == "explicit" || mode == "empty" || mode == "condition-false" || mode == "update" || (mode == "pre-provisioned" && family == "snapshot") {
					require.Equal(t, before, obj)
				}
			})
		}
	}
}

func TestStorageClassMutationCompositionAndAnnotation(t *testing.T) {
	compiler, err := cache.NewCELCache()
	require.NoError(t, err)
	obj := claimObject(omitted{})
	obj.SetAnnotations(map[string]string{corev1.BetaStorageClassAnnotation: "bronze"})
	mutation := rules.NamespaceRuleMutation{Action: rules.MutationActionReplace, Storage: rules.StorageMutation{Classes: rules.StorageClassMutation{Storage: "gold", Attributes: "fast"}}}
	next := rules.NamespaceRuleMutation{Conditions: []rules.AdmissionCondition{{Expression: `object.spec.storageClassName == "gold" && object.spec.volumeAttributesClassName == "fast"`}}, Action: rules.MutationActionReplace, Storage: rules.StorageMutation{Classes: rules.StorageClassMutation{Attributes: "faster"}}}
	body := &rules.NamespaceRuleBodyNamespace{Mutate: []rules.NamespaceRuleMutation{mutation, next}}
	response := MetadataRules(compiler).OnCreate(nil, nil, obj, nil, nil, nil, []*rules.NamespaceRuleBodyNamespace{body})(t.Context(), listenerSetRequest(t, obj, admissionv1.Create, ""))
	require.NotNil(t, response)
	require.True(t, response.Allowed)
	require.Equal(t, "gold", obj.GetAnnotations()[corev1.BetaStorageClassAnnotation])
	value, _, err := unstructured.NestedString(obj.Object, "spec", "volumeAttributesClassName")
	require.NoError(t, err)
	require.Equal(t, "faster", value)
}

func BenchmarkStorageClassMutation(b *testing.B) {
	for _, count := range []int{1, 32} {
		for _, mode := range []string{"merge", "replace", "skip"} {
			b.Run(fmt.Sprintf("rules=%d/%s", count, mode), func(b *testing.B) {
				obj := claimObject(omitted{})
				body := &rules.NamespaceRuleBodyNamespace{}
				for range count {
					mutation := rules.NamespaceRuleMutation{Storage: rules.StorageMutation{Classes: rules.StorageClassMutation{Storage: "gold"}}}
					if mode == "replace" {
						mutation.Action = rules.MutationActionReplace
					}
					if mode == "skip" {
						mutation.Storage.Classes.Storage = ""
						mutation.Devices.Classes.Device = "gpu"
					}
					body.Mutate = append(body.Mutate, mutation)
				}
				h := MetadataRules(nil)
				req := listenerSetRequest(b, obj, admissionv1.Create, "")
				b.ReportAllocs()
				for b.Loop() {
					resp := h.OnCreate(nil, nil, obj.DeepCopy(), nil, nil, nil, []*rules.NamespaceRuleBodyNamespace{body})(b.Context(), req)
					if mode == "skip" {
						if resp != nil {
							b.Fatal("expected no mutation")
						}
					} else if resp == nil || !resp.Allowed {
						b.Fatal("expected class assignment")
					}
				}
			})
		}
	}
}
