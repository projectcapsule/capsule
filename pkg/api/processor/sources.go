// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
)

// SourceObjects holds the physical inputs of one full reconciliation. It is
// populated only after the collector's namespace and resource checks succeed.
// API versions do not distinguish incarnations of the same Kubernetes object.
type SourceObjects struct {
	keys map[gvk.ResourceKey]struct{}
}

func (s *SourceObjects) Insert(key gvk.ResourceKey) {
	if s == nil {
		return
	}

	if s.keys == nil {
		s.keys = make(map[gvk.ResourceKey]struct{})
	}

	key.Version = ""
	s.keys[key] = struct{}{}
}

func (s *SourceObjects) Contains(obj *unstructured.Unstructured) bool {
	if s == nil || len(s.keys) == 0 {
		return false
	}

	key, valid := gvk.KeyFromUnstructured(obj)
	if !valid {
		return false
	}

	key.Version = ""
	_, exists := s.keys[key]

	return exists
}
