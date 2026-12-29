// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package cfg

import (
	"slices"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
)

func TestNamespaceCleanupWarnings(t *testing.T) {
	t.Parallel()

	retained := []string{"cluster.cluster.x-k8s.io"}

	for _, tt := range []struct {
		name    string
		cleanup capsulev1beta2.NamespaceCleanupConfiguration
		want    []string
	}{
		{name: "nothing configured"},
		{name: "switch set explicitly", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{ForceFinalizerRemoval: new(true), RetainedFinalizers: retained}},
		{name: "relying on the default", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{RetainedFinalizers: retained}, want: []string{configuration.ForceFinalizerRemovalDefaultWarning}},
		{name: "list without effect", cleanup: capsulev1beta2.NamespaceCleanupConfiguration{ForceFinalizerRemoval: new(false), RetainedFinalizers: retained}, want: []string{configuration.RetainedFinalizersIgnoredWarning}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			config := &capsulev1beta2.CapsuleConfiguration{Spec: capsulev1beta2.CapsuleConfigurationSpec{NamespaceCleanup: tt.cleanup}}
			handler := WarningHandler()

			for operation, response := range map[string]*admission.Response{
				"create": handler.OnCreate(nil, nil, config, nil, nil)(t.Context(), admission.Request{}),
				"update": handler.OnUpdate(nil, nil, config, &capsulev1beta2.CapsuleConfiguration{}, nil, nil)(t.Context(), admission.Request{}),
			} {
				if !response.Allowed || !slices.Equal(response.Warnings, tt.want) {
					t.Fatalf("%s: allowed=%t warnings=%v, want %v", operation, response.Allowed, response.Warnings, tt.want)
				}
			}
		})
	}
}
