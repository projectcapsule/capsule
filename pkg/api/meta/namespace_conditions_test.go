// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package meta_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/projectcapsule/capsule/pkg/api/meta"
)

func TestNewNamespaceCordonedCondition(t *testing.T) {
	cordoned := meta.NewNamespaceCordonedCondition(true)
	assert.Equal(t, corev1.NamespaceConditionType("projectcapsule.dev/Cordoned"), cordoned.Type)
	assert.Equal(t, corev1.ConditionTrue, cordoned.Status)
	assert.Equal(t, meta.CordonedReason, cordoned.Reason)
	assert.Equal(t, "namespace is cordoned", cordoned.Message)

	active := meta.NewNamespaceCordonedCondition(false)
	assert.Equal(t, meta.NamespaceCordonedCondition, active.Type)
	assert.Equal(t, corev1.ConditionFalse, active.Status)
	assert.Equal(t, meta.ActiveReason, active.Reason)
	assert.Equal(t, "not cordoned", active.Message)
}

func TestIsCapsuleNamespaceCondition(t *testing.T) {
	for conditionType, want := range map[corev1.NamespaceConditionType]bool{
		meta.NamespaceCordonedCondition:          true,
		"projectcapsule.dev/Ready":               true,
		"Cordoned":                               false,
		"example.com/Cordoned":                   false,
		corev1.NamespaceDeletionContentFailure:   false,
		"capsule.clastix.io/Cordoned":            false,
		"projectcapsule.dev.example.com/Ready":   false,
		corev1.NamespaceConditionType(""):        false,
		corev1.NamespaceFinalizersRemaining:      false,
		corev1.NamespaceDeletionDiscoveryFailure: false,
	} {
		assert.Equal(t, want, meta.IsCapsuleNamespaceCondition(conditionType), conditionType)
	}
}

func TestSetNamespaceCondition(t *testing.T) {
	past := metav1.NewTime(time.Unix(0, 0))
	native := corev1.NamespaceCondition{Type: corev1.NamespaceDeletionContentFailure, Status: corev1.ConditionFalse, Reason: "ContentDeleted", LastTransitionTime: past}
	foreign := corev1.NamespaceCondition{Type: "example.com/Probe", Status: corev1.ConditionTrue, Reason: "Probed", LastTransitionTime: past}

	t.Run("appends a missing condition with a transition time", func(t *testing.T) {
		conditions := []corev1.NamespaceCondition{native, foreign}

		assert.True(t, meta.SetNamespaceCondition(&conditions, meta.NewNamespaceCordonedCondition(false)))
		assert.Len(t, conditions, 3)
		assert.Equal(t, []corev1.NamespaceCondition{native, foreign}, conditions[:2], "other conditions must not change")
		assert.False(t, conditions[2].LastTransitionTime.IsZero())
		assert.True(t, meta.HasNamespaceCondition(conditions, meta.NewNamespaceCordonedCondition(false)))
	})

	t.Run("leaves an equal condition alone", func(t *testing.T) {
		current := meta.NewNamespaceCordonedCondition(true)
		current.LastTransitionTime = past
		conditions := []corev1.NamespaceCondition{current}

		assert.False(t, meta.SetNamespaceCondition(&conditions, meta.NewNamespaceCordonedCondition(true)))
		assert.Equal(t, []corev1.NamespaceCondition{current}, conditions)
	})

	t.Run("keeps the transition time when only the message changes", func(t *testing.T) {
		current := meta.NewNamespaceCordonedCondition(true)
		current.Message = "older message"
		current.LastTransitionTime = past
		conditions := []corev1.NamespaceCondition{native, current}

		assert.True(t, meta.SetNamespaceCondition(&conditions, meta.NewNamespaceCordonedCondition(true)))
		assert.Equal(t, "namespace is cordoned", conditions[1].Message)
		assert.Equal(t, past, conditions[1].LastTransitionTime)
		assert.Equal(t, native, conditions[0])
	})

	t.Run("moves the transition time when the status changes", func(t *testing.T) {
		current := meta.NewNamespaceCordonedCondition(true)
		current.LastTransitionTime = past
		conditions := []corev1.NamespaceCondition{current, foreign}

		assert.True(t, meta.SetNamespaceCondition(&conditions, meta.NewNamespaceCordonedCondition(false)))
		assert.Equal(t, corev1.ConditionFalse, conditions[0].Status)
		assert.Equal(t, meta.ActiveReason, conditions[0].Reason)
		assert.True(t, conditions[0].LastTransitionTime.After(past.Time))
		assert.Equal(t, foreign, conditions[1])
	})
}

func TestHasNamespaceCondition(t *testing.T) {
	cordoned := meta.NewNamespaceCordonedCondition(true)

	assert.False(t, meta.HasNamespaceCondition(nil, cordoned))
	assert.True(t, meta.HasNamespaceCondition([]corev1.NamespaceCondition{cordoned}, cordoned))
	assert.False(t, meta.HasNamespaceCondition([]corev1.NamespaceCondition{cordoned}, meta.NewNamespaceCordonedCondition(false)))

	stale := cordoned
	stale.Message = "older message"
	assert.False(t, meta.HasNamespaceCondition([]corev1.NamespaceCondition{stale}, cordoned))

	moved := cordoned
	moved.LastTransitionTime = metav1.Now()
	assert.True(t, meta.HasNamespaceCondition([]corev1.NamespaceCondition{moved}, cordoned), "transition time is not compared")
}

func TestCapsuleNamespaceConditionsEqual(t *testing.T) {
	past := metav1.NewTime(time.Unix(0, 0))
	later := metav1.NewTime(time.Unix(3600, 0))
	cordoned := meta.NewNamespaceCordonedCondition(true)
	cordoned.LastTransitionTime = past
	native := corev1.NamespaceCondition{Type: corev1.NamespaceDeletionContentFailure, Status: corev1.ConditionFalse, Reason: "ContentDeleted", LastTransitionTime: past}
	foreign := corev1.NamespaceCondition{Type: "example.com/Probe", Status: corev1.ConditionTrue, Reason: "Probed", LastTransitionTime: past}

	with := func(change func(*corev1.NamespaceCondition)) corev1.NamespaceCondition {
		condition := cordoned
		change(&condition)

		return condition
	}

	current := []corev1.NamespaceCondition{native, cordoned, foreign}

	for name, tc := range map[string]struct {
		next  []corev1.NamespaceCondition
		equal bool
	}{
		"unchanged":                    {next: current, equal: true},
		"native condition updated":     {next: []corev1.NamespaceCondition{{Type: native.Type, Status: corev1.ConditionTrue, Reason: "ContentDeletionFailed", LastTransitionTime: later}, cordoned, foreign}, equal: true},
		"foreign condition removed":    {next: []corev1.NamespaceCondition{native, cordoned}, equal: true},
		"other conditions reordered":   {next: []corev1.NamespaceCondition{foreign, native, cordoned}, equal: true},
		"capsule condition removed":    {next: []corev1.NamespaceCondition{native, foreign}},
		"capsule condition duplicated": {next: []corev1.NamespaceCondition{native, cordoned, cordoned, foreign}},
		"status changed":               {next: []corev1.NamespaceCondition{native, meta.NewNamespaceCordonedCondition(false), foreign}},
		"reason changed":               {next: []corev1.NamespaceCondition{native, with(func(c *corev1.NamespaceCondition) { c.Reason = "Forged" }), foreign}},
		"message changed":              {next: []corev1.NamespaceCondition{native, with(func(c *corev1.NamespaceCondition) { c.Message = "forged" }), foreign}},
		"transition time changed":      {next: []corev1.NamespaceCondition{native, with(func(c *corev1.NamespaceCondition) { c.LastTransitionTime = later }), foreign}},
		"another capsule type added":   {next: []corev1.NamespaceCondition{native, cordoned, {Type: "projectcapsule.dev/Ready", Status: corev1.ConditionTrue}, foreign}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.equal, meta.CapsuleNamespaceConditionsEqual(current, tc.next))
			assert.Equal(t, tc.equal, meta.CapsuleNamespaceConditionsEqual(tc.next, current), "must not depend on the argument order")
		})
	}

	assert.True(t, meta.CapsuleNamespaceConditionsEqual(nil, []corev1.NamespaceCondition{native, foreign}))
	assert.False(t, meta.CapsuleNamespaceConditionsEqual(nil, []corev1.NamespaceCondition{cordoned}))
}
