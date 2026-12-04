// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package mutation

import (
	"context"
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/ruleengine"
)

const attributeClassField = "volumeAttributesClassName"

func isClaim(gvk schema.GroupVersionKind) bool {
	return gvk.Group == corev1.GroupName && gvk.Kind == "PersistentVolumeClaim"
}

func isSnapshot(gvk schema.GroupVersionKind) bool {
	return gvk.Group == "snapshot.storage.k8s.io" && gvk.Kind == "VolumeSnapshot" && gvk.Version == "v1"
}

// MutateStorageClasses applies the storage class families of each entry
// together, so subsequent conditions see the complete preceding mutation. Only
// changed projections are copied, and nothing is published until all entries pass.
func MutateStorageClasses(ctx context.Context, obj *unstructured.Unstructured, bodies []*rules.NamespaceRuleBodyNamespace, conditions *ruleengine.ConditionEvaluator) (bool, error) {
	if obj == nil || (!isClaim(obj.GroupVersionKind()) && !isSnapshot(obj.GroupVersionKind())) {
		return false, nil
	}

	snapshot := isSnapshot(obj.GroupVersionKind())
	if !hasStorageClassDefaults(bodies, snapshot) {
		return false, nil
	}

	if snapshot {
		eligible, err := dynamicSnapshot(obj)
		if err != nil || !eligible {
			return false, err
		}
	}

	spec, _ := obj.Object["spec"].(map[string]any)
	if raw := obj.Object["spec"]; raw != nil && spec == nil {
		return false, fmt.Errorf("spec must be an object")
	}

	state := storageClassMutation{original: obj, working: obj, spec: spec}

	for i, body := range bodies {
		if body == nil {
			continue
		}

		for j := range body.Mutate {
			if err := state.apply(ctx, &body.Mutate[j], snapshot, conditions); err != nil {
				return false, fmt.Errorf("rules[%d].mutate[%d]: %w", i, j, err)
			}
		}
	}

	if state.working == obj {
		return false, nil
	}

	obj.Object = state.working.Object

	return true, nil
}

// dynamicSnapshot excludes pre-provisioned snapshots and members created by
// group snapshot controllers, which already carry their source's class.
func dynamicSnapshot(obj *unstructured.Unstructured) (bool, error) {
	source, _, err := unstructured.NestedMap(obj.Object, "spec", "source")
	if err != nil {
		return false, err
	}

	if source["volumeSnapshotContentName"] != nil {
		return false, nil
	}

	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == "VolumeGroupSnapshot" && strings.HasPrefix(ref.APIVersion, "groupsnapshot.storage.k8s.io/") {
			return false, nil
		}
	}

	return true, nil
}

type storageClassMutation struct {
	original, working *unstructured.Unstructured
	spec              map[string]any
}

func (s *storageClassMutation) apply(ctx context.Context, mutation *rules.NamespaceRuleMutation, snapshot bool, conditions *ruleengine.ConditionEvaluator) error {
	assignments := storageAssignments(mutation.Storage.Classes, snapshot)
	if assignments[0].name == "" && assignments[1].name == "" {
		return nil
	}

	if mutation.Action != "" && mutation.Action != rules.MutationActionMerge && mutation.Action != rules.MutationActionReplace {
		return fmt.Errorf("action: unsupported mutation action %q", mutation.Action)
	}

	// Avoid conditions on entries whose merge cannot change a field.
	var changes [2]bool

	for i, assignment := range assignments {
		changed, err := storageAssignmentChanges(s.working, s.spec, assignment, mutation.Action == rules.MutationActionReplace)
		if err != nil {
			return err
		}

		changes[i] = changed
	}

	if !changes[0] && !changes[1] {
		return nil
	}

	conditions.ResetObject()

	matched, err := conditions.Matches(ctx, s.working, mutation.Conditions)
	if err != nil || !matched {
		return err
	}

	for i, assignment := range assignments {
		if changes[i] {
			s.assign(assignment)
		}
	}

	return nil
}

func (s *storageClassMutation) assign(assignment storageAssignment) {
	if s.working == s.original {
		s.spec = maps.Clone(s.spec)
		if s.spec == nil {
			s.spec = map[string]any{}
		}

		s.working = &unstructured.Unstructured{Object: maps.Clone(s.original.Object)}
		s.working.Object["spec"] = s.spec
	}

	s.spec[assignment.field] = assignment.name

	if assignment.field != "storageClassName" {
		return
	}

	// Kubernetes still recognizes this legacy reference; synchronize it when set.
	if _, present := s.original.GetAnnotations()[corev1.BetaStorageClassAnnotation]; !present {
		return
	}

	metadata, _ := s.working.Object["metadata"].(map[string]any)
	metadata = maps.Clone(metadata)
	annotations, _ := metadata["annotations"].(map[string]any)
	annotations = maps.Clone(annotations)
	annotations[corev1.BetaStorageClassAnnotation] = assignment.name
	metadata["annotations"] = annotations
	s.working.Object["metadata"] = metadata
}

type storageAssignment struct{ field, name string }

func storageAssignments(classes rules.StorageClassMutation, snapshot bool) [2]storageAssignment {
	if snapshot {
		return [2]storageAssignment{{"volumeSnapshotClassName", classes.Snapshot}, {}}
	}

	return [2]storageAssignment{{"storageClassName", classes.Storage}, {attributeClassField, classes.Attributes}}
}

func hasStorageClassDefaults(bodies []*rules.NamespaceRuleBodyNamespace, snapshot bool) bool {
	for _, body := range bodies {
		if body == nil {
			continue
		}

		for _, mutation := range body.Mutate {
			c := mutation.Storage.Classes
			if snapshot && c.Snapshot != "" || !snapshot && (c.Storage != "" || c.Attributes != "") {
				return true
			}
		}
	}

	return false
}

func claimClassField(spec map[string]any, field string) (string, bool, error) {
	value := spec[field]
	if value == nil {
		return "", false, nil
	}

	name, ok := value.(string)
	if !ok {
		return "", false, fmt.Errorf("spec.%s must be a string", field)
	}

	return name, true, nil
}

func storageAssignmentChanges(obj *unstructured.Unstructured, spec map[string]any, assignment storageAssignment, replace bool) (bool, error) {
	if assignment.name == "" {
		return false, nil
	}

	current, set, err := claimClassField(spec, assignment.field)
	if err != nil {
		return false, err
	}

	legacy, present := obj.GetAnnotations()[corev1.BetaStorageClassAnnotation]
	if assignment.field == "storageClassName" && present {
		if !replace {
			return false, nil
		}

		if legacy != assignment.name {
			return true, nil
		}
	}

	if set && !replace {
		return false, nil
	}

	return !set || current != assignment.name, nil
}
