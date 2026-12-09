// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
)

// SourceObjects holds the physical inputs of one reconciliation. It is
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

// ValidateTargets rejects writes onto any selected input, across resource blocks
// and origins, before reconciliation can prune or apply any objects.
func (s *SourceObjects) ValidateTargets(acc Accumulator) error {
	if s == nil || len(s.keys) == 0 {
		return nil
	}

	for _, item := range acc {
		if item == nil || item.Objects == nil {
			continue
		}

		for _, obj := range *item.Objects {
			key, valid := gvk.KeyFromUnstructured(obj.Object)
			if !valid {
				continue
			}

			key.Version = ""
			_, exists := s.keys[key]
			// Cluster-scoped inputs were scope-validated during collection.
			// Their replicas may still carry a logical target namespace until
			// apply resolves scope and removes it.
			if !exists && key.Namespace != "" {
				root := key
				root.Namespace = ""
				_, exists = s.keys[root]
			}

			if exists {
				return fmt.Errorf("replication target %s/%s %q in namespace %q conflicts with a selected source", key.Group, key.Kind, key.Name, key.Namespace)
			}
		}
	}

	return nil
}
