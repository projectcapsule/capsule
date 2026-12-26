// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	evt "github.com/projectcapsule/capsule/pkg/runtime/events"
)

func TestNamespaceCleanupForceFinalizerRemoval(t *testing.T) {
	const hold, retained = "example.com/release-hardware", "example.com/retained"

	for _, tt := range []struct {
		name           string
		cleanup        capsulev1beta2.NamespaceCleanupConfiguration
		wantFinalizers []string
		wantEvent      bool
	}{
		{name: "unset strips and reports", wantEvent: true},
		{name: "enabled strips and reports", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{ForceFinalizerRemoval: new(true)}, wantEvent: true},
		{name: "enabled without anything to strip stays silent", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{ForceFinalizerRemoval: new(true), RetainedFinalizers: []string{hold}}, wantFinalizers: []string{hold}},
		{name: "disabled leaves finalizers", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{ForceFinalizerRemoval: new(false)}, wantFinalizers: []string{hold}},
		{name: "disabled ignores the retained list", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{ForceFinalizerRemoval: new(false), RetainedFinalizers: []string{retained}}, wantFinalizers: []string{hold}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tnt := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid"}
			ns := cleanupOwnedNamespace(tnt, "cleanup", true)
			held := &corev1.ConfigMap{Name: "held", Namespace: ns.Name, UID: "held-uid", ResourceVersion: "1", Finalizers: []string{hold}}
			held.SetDeletionTimestamp(ns.DeletionTimestamp)
			manager, dyn := namespaceCleanupFixture(t, tnt, ns)
			recorder := events.NewFakeRecorder(10)
			manager.Recorder = recorder
			manager.Configuration = cleanupTestConfiguration{cleanup: tt.cleanup}

			if err := dyn.Tracker().Add(held); err != nil {
				t.Fatal(err)
			}

			result, err := manager.reconcileNamespaceCleanup(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ns)})
			if err != nil {
				t.Fatal(err)
			}

			if result.RequeueAfter != namespaceCleanupRetryPeriod {
				t.Fatalf("requeue=%s, want %s", result.RequeueAfter, namespaceCleanupRetryPeriod)
			}

			current, err := dyn.Tracker().Get(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, ns.Name, held.Name)
			if err != nil {
				t.Fatal(err)
			}

			if got := current.(*corev1.ConfigMap).Finalizers; !slices.Equal(got, tt.wantFinalizers) {
				t.Fatalf("finalizers=%v, want %v", got, tt.wantFinalizers)
			}

			if !tt.wantEvent {
				if len(recorder.Events) != 0 {
					t.Fatalf("unexpected event: %s", <-recorder.Events)
				}

				return
			}

			if len(recorder.Events) != 1 {
				t.Fatalf("events=%d, want one per pass", len(recorder.Events))
			}

			event := <-recorder.Events
			for _, want := range []string{corev1.EventTypeWarning, evt.ReasonForcedNamespaceCleanup} {
				if !strings.Contains(event, want) {
					t.Fatalf("event=%q, want %q", event, want)
				}
			}
		})
	}
}

func TestNamespaceCleanupForceRemovalAppliesToHeldNamespaces(t *testing.T) {
	const hold = "example.com/release-hardware"

	tnt := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "tenant-a-uid"}
	ns := cleanupOwnedNamespace(tnt, "cleanup", true)
	held := &corev1.ConfigMap{Name: "held", Namespace: ns.Name, UID: "held-uid", ResourceVersion: "1", Finalizers: []string{hold}}
	held.SetDeletionTimestamp(ns.DeletionTimestamp)
	manager, dyn := namespaceCleanupFixture(t, tnt, ns)

	if err := dyn.Tracker().Add(held); err != nil {
		t.Fatal(err)
	}

	reconcileWith := func(force bool) []string {
		t.Helper()

		manager.Configuration = cleanupTestConfiguration{cleanup: capsulev1beta2.NamespaceCleanupConfiguration{GracePeriod: &metav1.Duration{}, ForceFinalizerRemoval: new(force)}}
		if _, err := manager.reconcileNamespaceCleanup(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ns)}); err != nil {
			t.Fatal(err)
		}

		current, err := dyn.Tracker().Get(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, ns.Name, held.Name)
		if err != nil {
			t.Fatal(err)
		}

		return current.(*corev1.ConfigMap).Finalizers
	}

	if got := reconcileWith(false); !slices.Equal(got, []string{hold}) {
		t.Fatalf("finalizers=%v while disabled", got)
	}

	if got := reconcileWith(true); len(got) != 0 {
		t.Fatalf("finalizers=%v once enabled", got)
	}
}
