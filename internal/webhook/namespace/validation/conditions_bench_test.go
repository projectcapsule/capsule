// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
)

// Updates that leave Capsule's conditions alone must cost what they did, and
// forged writes must be denied before any read.
func BenchmarkNamespaceConditionAdmission(b *testing.B) {
	b.Setenv(configuration.EnvironmentServiceaccountName, "capsule")
	b.Setenv(configuration.EnvironmentControllerNamespace, "capsule-system")

	cordon := func(ns *corev1.Namespace) {
		ns.Status.Conditions[0] = meta.NewNamespaceCordonedCondition(true)
		ns.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Unix(3600, 0).UTC())
	}

	for _, tenants := range []int{1, 1000} {
		for _, tc := range []struct {
			name        string
			terminating bool
			subresource string
			user        string
			change      func(*corev1.Namespace)
			denied      bool
		}{
			{name: "active/metadata", user: "system:kube-controller-manager", change: func(ns *corev1.Namespace) { ns.Annotations["example.com/key-0"] = "changed" }},
			{name: "active/foreign-condition", subresource: "status", user: "admin", change: func(ns *corev1.Namespace) {
				ns.Status.Conditions = append(ns.Status.Conditions, corev1.NamespaceCondition{Type: "example.com/Probe", Status: corev1.ConditionTrue, Reason: "Probed"})
			}},
			{name: "active/controller", subresource: "status", user: "system:serviceaccount:capsule-system:capsule", change: cordon},
			{name: "active/forged", subresource: "status", user: "admin", change: cordon, denied: true},
			{name: "terminating/native-status", terminating: true, subresource: "status", user: "system:kube-controller-manager", change: func(ns *corev1.Namespace) {
				ns.Status.Phase = corev1.NamespaceTerminating
				ns.Status.Conditions = append(ns.Status.Conditions, corev1.NamespaceCondition{Type: corev1.NamespaceDeletionContentFailure, Status: corev1.ConditionFalse, Reason: "ContentDeleted"})
			}},
			{name: "terminating/forged", terminating: true, subresource: "status", user: "system:kube-controller-manager", change: cordon, denied: true},
		} {
			b.Run(fmt.Sprintf("tenants=%d/%s", tenants, tc.name), func(b *testing.B) {
				cl, oldNs, reads := namespaceTerminationFixture(b, tenants, 16, "live")
				if !tc.terminating {
					oldNs.DeletionTimestamp = nil
				}

				active := meta.NewNamespaceCordonedCondition(false)
				active.LastTransitionTime = metav1.NewTime(time.Unix(0, 0).UTC())
				oldNs.Status.Conditions = []corev1.NamespaceCondition{active}

				newNs := oldNs.DeepCopy()
				tc.change(newNs)

				req := namespaceUpdateRequest(b, oldNs, newNs, tc.subresource)
				req.UserInfo.Username = tc.user
				handler := NamespaceHandler(lifecycleConfiguration{})
				decoder := admission.NewDecoder(cl.Scheme())
				recorder := events.NewEventRecorder(nil, logr.Discard(), nil, nil)

				b.ReportAllocs()

				for b.Loop() {
					response := handler.OnUpdate(cl, cl, decoder, recorder)(b.Context(), req)
					if denied := response != nil && !response.Allowed; denied != tc.denied {
						b.Fatalf("response=%v", response)
					}
				}

				b.ReportMetric(float64(*reads)/float64(b.N), "GET/op")
			})
		}
	}
}
