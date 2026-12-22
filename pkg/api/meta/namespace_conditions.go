// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package meta

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// NamespaceConditionPrefix prefixes the Namespace condition types owned by
	// Capsule. Only the Capsule controller may add, change or remove them.
	NamespaceConditionPrefix = "projectcapsule.dev/"

	// NamespaceCordonedCondition reports whether a namespace is cordoned. It is
	// observed state: admission keeps enforcing cordoning from the cordoned
	// label and Tenant.spec.cordoned, never from this condition.
	NamespaceCordonedCondition corev1.NamespaceConditionType = NamespaceConditionPrefix + "Cordoned"
)

// IsCapsuleNamespaceCondition reports whether Capsule owns the condition type.
func IsCapsuleNamespaceCondition(conditionType corev1.NamespaceConditionType) bool {
	return strings.HasPrefix(string(conditionType), NamespaceConditionPrefix)
}

// NewNamespaceCordonedCondition returns the Cordoned condition for a namespace
// that carries the cordoned label (cordoned) or not.
func NewNamespaceCordonedCondition(cordoned bool) corev1.NamespaceCondition {
	if cordoned {
		return corev1.NamespaceCondition{
			Type:    NamespaceCordonedCondition,
			Status:  corev1.ConditionTrue,
			Reason:  CordonedReason,
			Message: "namespace is cordoned",
		}
	}

	return corev1.NamespaceCondition{
		Type:    NamespaceCordonedCondition,
		Status:  corev1.ConditionFalse,
		Reason:  ActiveReason,
		Message: "not cordoned",
	}
}

// HasNamespaceCondition reports whether conditions already holds condition,
// comparing type, status, reason and message. Use it to skip writes that
// would not change anything.
func HasNamespaceCondition(conditions []corev1.NamespaceCondition, condition corev1.NamespaceCondition) bool {
	for i := range conditions {
		if conditions[i].Type == condition.Type {
			return conditions[i].Status == condition.Status &&
				conditions[i].Reason == condition.Reason &&
				conditions[i].Message == condition.Message
		}
	}

	return false
}

// SetNamespaceCondition sets condition in conditions, matched by type, and
// reports whether the list changed. LastTransitionTime only moves when the
// status changes, and conditions of other types are left untouched.
func SetNamespaceCondition(conditions *[]corev1.NamespaceCondition, condition corev1.NamespaceCondition) bool {
	for i := range *conditions {
		current := &(*conditions)[i]
		if current.Type != condition.Type {
			continue
		}

		if current.Status == condition.Status && current.Reason == condition.Reason && current.Message == condition.Message {
			return false
		}

		if current.Status != condition.Status {
			current.LastTransitionTime = metav1.Now()
		}

		current.Status = condition.Status
		current.Reason = condition.Reason
		current.Message = condition.Message

		return true
	}

	condition.LastTransitionTime = metav1.Now()
	*conditions = append(*conditions, condition)

	return true
}

// CapsuleNamespaceConditionsEqual reports whether a and b hold the same
// Capsule-owned conditions, in the same order, including lastTransitionTime.
// Conditions of other owners are ignored. It allocates nothing.
func CapsuleNamespaceConditionsEqual(a, b []corev1.NamespaceCondition) bool {
	i, j := 0, 0

	for {
		i = nextCapsuleNamespaceCondition(a, i)
		j = nextCapsuleNamespaceCondition(b, j)

		if i == len(a) || j == len(b) {
			return i == len(a) && j == len(b)
		}

		if a[i].Type != b[j].Type || a[i].Status != b[j].Status || a[i].Reason != b[j].Reason ||
			a[i].Message != b[j].Message || !a[i].LastTransitionTime.Equal(&b[j].LastTransitionTime) {
			return false
		}

		i++
		j++
	}
}

func nextCapsuleNamespaceCondition(conditions []corev1.NamespaceCondition, from int) int {
	for from < len(conditions) && !IsCapsuleNamespaceCondition(conditions[from].Type) {
		from++
	}

	return from
}
