// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"context"
	"encoding/json"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/workloads"
)

// Controller updates can launch new claims from unchanged templates. Pods and
// claims cannot change their templates, so their unchanged references still skip.
func recheckClaimTemplates(gvk schema.GroupVersionKind) bool {
	target, supported := rules.WorkloadTargetForGVK(gvk)

	return supported && target != rules.ValidatePod
}

func claimScaleUp(req admission.Request) (bool, error) {
	if req.SubResource != "scale" || req.Operation != admissionv1.Update || workloads.ScaleWorkloadGVK(req.Resource).Empty() {
		return false, nil
	}

	var old, current struct {
		Spec struct {
			Replicas int32 `json:"replicas"`
		} `json:"spec"`
	}

	if err := json.Unmarshal(req.Object.Raw, &current); err != nil {
		return false, fmt.Errorf("decode scale: %w", err)
	}

	if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
		return false, fmt.Errorf("decode old scale: %w", err)
	}

	return current.Spec.Replicas > old.Spec.Replicas, nil
}

// claimTemplateRequest resolves a scale-up only after audience filtering found a
// class policy. Conditions see the parent with the requested replica count, and
// retain the original scale request identity and subresource context.
func claimTemplateRequest(ctx context.Context, reader client.Reader, req admission.Request) (admission.Request, client.Object, error) {
	if req.SubResource != "scale" {
		return req, nil, nil
	}

	var scale autoscalingv1.Scale
	if err := json.Unmarshal(req.Object.Raw, &scale); err != nil {
		return req, nil, fmt.Errorf("decode scale: %w", err)
	}

	gvk := workloads.ScaleWorkloadGVK(req.Resource)
	parent := &unstructured.Unstructured{}
	parent.SetGroupVersionKind(gvk)

	if err := reader.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: req.Name}, parent); err != nil {
		return req, nil, fmt.Errorf("read scale parent: %w", err)
	}

	if scale.UID != "" && scale.UID != parent.GetUID() {
		return req, nil, fmt.Errorf("scale parent changed; retry")
	}

	if err := unstructured.SetNestedField(parent.Object, int64(scale.Spec.Replicas), "spec", "replicas"); err != nil {
		return req, nil, fmt.Errorf("set scale parent replicas: %w", err)
	}

	raw, err := json.Marshal(parent)
	if err != nil {
		return req, nil, fmt.Errorf("encode scale parent: %w", err)
	}

	projected := req
	projected.Object.Raw = raw
	projected.Kind.Group, projected.Kind.Version, projected.Kind.Kind = gvk.Group, gvk.Version, gvk.Kind
	projected.Operation, projected.SubResource = admissionv1.Create, ""

	return projected, parent, nil
}
