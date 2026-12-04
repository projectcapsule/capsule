// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
)

func TestStorageClassConditionalLaunch(t *testing.T) {
	body := storageRule(rules.ActionTypeDeny, rules.ClassMatch{Exact: []string{"bronze"}})
	body.Audience = []rules.Audience{{Kind: rules.AudienceKindUser, Name: "alice"}}
	body.Enforce.Conditions = []rules.AdmissionCondition{{Expression: "object.spec.replicas > 0"}}
	c, decoder := singleClassProfile(t, body)
	compiler, err := cache.NewCELCache()
	require.NoError(t, err)
	h := StorageClassHandler(nil, nil, nil, compiler)
	claim := claimTemplate("data", nil)
	claim.Spec.StorageClassName = new("bronze")
	paused := statefulSet("tenant-a", []corev1.PersistentVolumeClaim{claim})
	paused.Spec.Replicas = new(int32(0))
	active := paused.DeepCopy()
	active.Spec.Replicas = new(int32(1))
	require.Nil(t, h.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), objectRequest(t, paused, nil)), "paused fixture must be admitted")
	control := h.OnCreate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), objectRequest(t, active, nil))
	require.NotNil(t, control, "condition and owner audience must deny an active create")
	require.False(t, control.Allowed)
	require.NoError(t, c.Create(t.Context(), paused))
	t.Run("full update", func(t *testing.T) {
		response := h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), objectRequest(t, active, paused))
		if response == nil || response.Allowed {
			t.Fatal("owner scale-up bypassed the conditional storage deny while retaining the forbidden claim class")
		}
	})
	t.Run("scale subresource", func(t *testing.T) {
		old := &autoscalingv1.Scale{APIVersion: "autoscaling/v1", Kind: "Scale", ObjectMeta: paused.ObjectMeta, Spec: autoscalingv1.ScaleSpec{Replicas: 0}}
		updated := old.DeepCopy()
		updated.Spec.Replicas = 1
		req := objectRequest(t, updated, old)
		req.SubResource = "scale"
		req.Operation = admissionv1.Update
		req.Resource = metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
		response := h.OnUpdate(c, c, decoder, events.NewDiscardRecorder())(t.Context(), req)
		if response == nil || response.Allowed {
			t.Fatal("owner /scale request bypassed the conditional storage deny")
		}
	})
}
