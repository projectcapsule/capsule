// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package generic

import (
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"

	"github.com/projectcapsule/capsule/pkg/api/meta"
)

func TestProtectionWebhookRegistration(t *testing.T) {
	for _, hook := range []string{"replications"} {
		matches := protectionWebhookMatcher(t, hook)
		cases := []struct {
			name   string
			labels map[string]string
			want   bool
		}{
			{"no labels", nil, false},
			{"other controller", map[string]string{meta.CreatedByCapsuleLabel: meta.ValueController}, false},
			{"created only", map[string]string{meta.CreatedByCapsuleLabel: meta.ValueControllerReplications}, hook == "replications"},
			{"managed only", map[string]string{meta.NewManagedByCapsuleLabel: meta.ValueControllerReplications}, hook == "replications"},
			{"legacy replication protection", map[string]string{meta.ProtectedByCapsuleLabel: meta.ValueControllerReplications}, hook == "replications"},
			{"replication protection", map[string]string{meta.ReplicationProtectionLabel: meta.ValueTrue}, hook == "replications"},
			{"both controllers", map[string]string{meta.ReplicationProtectionLabel: meta.ValueTrue, (meta.ProtectionLabelPrefix + "example-addon"): meta.ValueTrue}, true},
			{"disabled markers", map[string]string{meta.ReplicationProtectionLabel: "false", (meta.ProtectionLabelPrefix + "example-addon"): "false"}, false},
		}
		for _, tc := range cases {
			for _, operation := range []string{"update", "remove labels", "add labels", "delete", "create"} {
				t.Run(hook+"/"+tc.name+"/"+operation, func(t *testing.T) {
					object, old := protectionRegistrationObject(tc.labels), protectionRegistrationObject(tc.labels)
					switch operation {
					case "remove labels":
						object = protectionRegistrationObject(nil)
					case "add labels":
						old = protectionRegistrationObject(nil)
					case "create":
						old = nil
					case "delete":
						object = nil
					}
					require.Equal(t, tc.want, matches(object, old))
				})
			}
		}
	}
}

// A Scale has no labels to select on, and a wildcard resource excludes
// subresources: scale needs its own rule and an unconditional match, while
// other subresources stay out of the protection webhook.
func TestProtectionWebhookScaleRegistration(t *testing.T) {
	matches := protectionWebhookMatcher(t, "replications")
	scale := map[string]any{"metadata": map[string]any{"name": "item", "namespace": "tenant-a"}}
	require.True(t, matches(scale, scale, "scale"))
	require.False(t, matches(scale, scale, "status"))
	require.False(t, matches(scale, scale))

	raw, err := os.ReadFile("../../../charts/capsule/values.yaml")
	require.NoError(t, err)
	var values struct {
		Webhooks struct {
			Hooks map[string]admissionregistrationv1.ValidatingWebhook
		}
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))
	var resources []string
	for _, rule := range values.Webhooks.Hooks["replications"].Rules {
		if slices.Contains(rule.Resources, "*/scale") {
			require.Equal(t, []admissionregistrationv1.OperationType{admissionregistrationv1.Update}, rule.Operations)
			require.Equal(t, []string{"*"}, rule.APIGroups)
			require.Equal(t, admissionregistrationv1.AllScopes, *rule.Scope)
		}
		resources = append(resources, rule.Resources...)
	}
	require.ElementsMatch(t, []string{"*", "*/scale"}, resources)
}

// Exercise the actual chart defaults, including selector AND condition behavior.
// The e2e cases verify their installation by the admission controller as well.
func protectionWebhookMatcher(t testing.TB, hook string) func(object, old map[string]any, subresource ...string) bool {
	t.Helper()
	raw, err := os.ReadFile("../../../charts/capsule/values.yaml")
	require.NoError(t, err)
	var values struct {
		Webhooks struct {
			Hooks map[string]admissionregistrationv1.ValidatingWebhook
		}
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))
	registration, exists := values.Webhooks.Hooks[hook]
	require.True(t, exists)
	require.Contains(t, registration.Rules[0].Operations, admissionregistrationv1.Create)
	selector := labels.Everything()
	if registration.ObjectSelector != nil {
		selector, err = metav1.LabelSelectorAsSelector(registration.ObjectSelector)
		require.NoError(t, err)
	}
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType), cel.Variable("request", cel.DynType))
	require.NoError(t, err)
	programs := make([]cel.Program, 0, len(registration.MatchConditions))
	for _, condition := range registration.MatchConditions {
		ast, issues := env.Compile(condition.Expression)
		require.NoError(t, issues.Err())
		program, err := env.Program(ast)
		require.NoError(t, err)
		programs = append(programs, program)
	}
	return func(object, old map[string]any, subresource ...string) bool {
		// The API server omits an empty subResource from the request.
		request := map[string]any{}
		if len(subresource) > 0 {
			request["subResource"] = subresource[0]
		}
		selected := false
		for _, obj := range []map[string]any{object, old} {
			if obj == nil {
				continue
			}
			set, _ := obj["metadata"].(map[string]any)["labels"].(map[string]string)
			selected = selected || selector.Matches(labels.Set(set))
		}
		if !selected {
			return false
		}
		var currentValue, oldValue any
		if object != nil {
			currentValue = object
		}
		if old != nil {
			oldValue = old
		}
		for _, program := range programs {
			result, _, err := program.Eval(map[string]any{"object": currentValue, "oldObject": oldValue, "request": request})
			require.NoError(t, err)
			if result.Value() != true {
				return false
			}
		}
		return true
	}
}

func protectionRegistrationObject(labels map[string]string) map[string]any {
	metadata := map[string]any{}
	if labels != nil {
		metadata["labels"] = labels
	}
	return map[string]any{"metadata": metadata}
}

func BenchmarkProtectionWebhookMatching(b *testing.B) {
	for _, hook := range []string{"replications"} {
		for _, selected := range []bool{false, true} {
			b.Run(fmt.Sprintf("hook=%s/selected=%t", hook, selected), func(b *testing.B) {
				matches := protectionWebhookMatcher(b, hook)
				fields := map[string]string{"example.org/unrelated": "value"}
				if selected {
					fields[meta.ReplicationProtectionLabel] = meta.ValueTrue
					fields[(meta.ProtectionLabelPrefix + "example-addon")] = meta.ValueTrue
				}
				object := protectionRegistrationObject(fields)
				b.ReportAllocs()
				for b.Loop() {
					if matches(object, object) != selected {
						b.Fatal("unexpected webhook selection")
					}
				}
			})
		}
	}
}
