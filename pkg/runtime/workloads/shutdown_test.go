// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package workloads

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestShutdownOnly(t *testing.T) {
	for _, tc := range []struct {
		name, group, kind string
		before, after     map[string]any
		want              bool
	}{
		{"scale to zero", "apps", "Deployment", map[string]any{"replicas": int64(2)}, map[string]any{"replicas": int64(0)}, true},
		{"already stopped", "apps", "Deployment", map[string]any{"replicas": int64(0)}, map[string]any{"replicas": int64(0)}, false},
		{"scale down", "apps", "StatefulSet", map[string]any{"replicas": int64(2)}, map[string]any{"replicas": int64(1)}, false},
		{"wrong group", "example.com", "Deployment", map[string]any{"replicas": int64(2)}, map[string]any{"replicas": int64(0)}, false},
		{"wrong type", "apps", "Deployment", map[string]any{"replicas": float64(2)}, map[string]any{"replicas": int64(0)}, false},
		{"missing replicas", "apps", "Deployment", map[string]any{}, map[string]any{"replicas": int64(0)}, false},
		{"nil spec", "apps", "Deployment", nil, map[string]any{"replicas": int64(0)}, false},
		{"suspend job", "batch", "Job", map[string]any{}, map[string]any{"suspend": true}, true},
		{"suspend cronjob", "batch", "CronJob", map[string]any{"suspend": false}, map[string]any{"suspend": true}, true},
		{"already suspended", "batch", "Job", map[string]any{"suspend": true}, map[string]any{"suspend": true}, false},
		{"malformed suspend", "batch", "Job", map[string]any{"suspend": "false"}, map[string]any{"suspend": true}, false},
		{"template edit", "apps", "Deployment", map[string]any{"replicas": int64(2), "template": map[string]any{"integer": int64(9007199254740992)}}, map[string]any{"replicas": int64(0), "template": map[string]any{"integer": int64(9007199254740993)}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, current := runtime.DeepCopyJSON(tc.before), runtime.DeepCopyJSON(tc.after)
			require.Equal(t, tc.want, ShutdownOnly(schema.GroupVersionKind{Group: tc.group, Version: "v1", Kind: tc.kind}, tc.before, tc.after))
			require.Equal(t, old, tc.before)
			require.Equal(t, current, tc.after)
		})
	}
}
