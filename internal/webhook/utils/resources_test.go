// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"testing"

	storagev1 "k8s.io/api/storage/v1"
)

func TestIsDefaultStorageClass(t *testing.T) {
	annotation := "storageclass.kubernetes.io/is-default-class"

	cases := []struct {
		name  string
		class *storagev1.StorageClass
		want  bool
	}{
		// A class that does not exist resolves to a nil pointer.
		{name: "class that does not exist", class: nil},
		{name: "class without annotations", class: &storagev1.StorageClass{Name: "standard"}},
		{name: "class with unrelated annotations", class: &storagev1.StorageClass{Name: "standard", Annotations: map[string]string{"description": "true"}}},
		{name: "class marked as not default", class: &storagev1.StorageClass{Name: "standard", Annotations: map[string]string{annotation: "false"}}},
		{name: "class marked as default", class: &storagev1.StorageClass{Name: "standard", Annotations: map[string]string{annotation: TRUE}}, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsDefaultStorageClass(tc.class); got != tc.want {
				t.Fatalf("expected %t, got %t", tc.want, got)
			}
		})
	}
}
