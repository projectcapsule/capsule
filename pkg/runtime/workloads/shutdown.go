// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package workloads

import (
	"reflect"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/projectcapsule/capsule/pkg/api/rules"
)

// ShutdownOnly reports a transition that cannot launch Pods or claims: scaling
// to zero or suspending a Job/CronJob, without changing any other spec field.
// Metadata may change. Inputs remain read-only, including their nested maps.
func ShutdownOnly(gvk schema.GroupVersionKind, old, current map[string]any) bool {
	target, supported := rules.WorkloadTargetForGVK(gvk)
	if !supported || old == nil || current == nil {
		return false
	}

	var field string

	//nolint:exhaustive // Other workloads have no shutdown-only transition.
	switch target {
	case rules.ValidateDeployment, rules.ValidateStatefulSet, rules.ValidateReplicaSet, rules.ValidateReplicationController:
		previous, before := old["replicas"].(int64)

		next, after := current["replicas"].(int64)

		if !before || !after || previous <= 0 || next != 0 {
			return false
		}

		field = "replicas"
	case rules.ValidateJob, rules.ValidateCronJob:
		previous, _, err := unstructured.NestedBool(old, "suspend")

		next, found, nextErr := unstructured.NestedBool(current, "suspend")

		if err != nil || nextErr != nil || previous || !found || !next {
			return false
		}

		field = "suspend"
	default:
		return false
	}

	// Compare the remaining fields without copying or modifying either spec.
	for key, previous := range old {
		if key == field {
			continue
		}

		next, found := current[key]
		if !found || !reflect.DeepEqual(previous, next) {
			return false
		}
	}

	for key := range current {
		if key == field {
			continue
		}

		if _, found := old[key]; !found {
			return false
		}
	}

	return true
}
