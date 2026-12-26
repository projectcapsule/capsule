// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/metrics"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
)

func TestReconcileLogsNamespaceCleanupWarning(t *testing.T) {
	retained := []string{"cluster.cluster.x-k8s.io"}

	for _, tt := range []struct {
		name    string
		cleanup capsulev1beta2.NamespaceCleanupConfiguration
		want    string
	}{
		{name: "nothing configured"},
		{name: "switch set explicitly", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{ForceFinalizerRemoval: new(true), RetainedFinalizers: retained}},
		{name: "relying on the default", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{RetainedFinalizers: retained}, want: configuration.ForceFinalizerRemovalDefaultWarning},
		{name: "list without effect", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{ForceFinalizerRemoval: new(false), RetainedFinalizers: retained}, want: configuration.RetainedFinalizersIgnoredWarning},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := capsulev1beta2.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}

			cfg := &capsulev1beta2.CapsuleConfiguration{Name: "capsule", Spec: capsulev1beta2.CapsuleConfigurationSpec{NamespaceCleanup: tt.cleanup}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cfg).WithStatusSubresource(cfg).Build()

			var logged strings.Builder

			log := funcr.New(func(_, args string) { logged.WriteString(args) }, funcr.Options{})
			r := &Manager{Client: c, reader: c, metrics: metrics.NewConfigRecorder(), Log: log}

			if _, err := r.Reconcile(t.Context(), reconcile.Request{Name: cfg.Name}); err != nil {
				t.Fatal(err)
			}

			if tt.want == "" && logged.Len() != 0 {
				t.Fatalf("unexpected log: %s", logged.String())
			}

			if !strings.Contains(logged.String(), tt.want) {
				t.Fatalf("log=%q, want %q", logged.String(), tt.want)
			}
		})
	}
}
