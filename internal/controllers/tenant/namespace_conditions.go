// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"context"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule/pkg/api/meta"
)

// publishNamespaceConditions reports cordoning on the Namespace status, from
// the same label admission selects on. ns must be the namespace as the API
// server accepted it, so the condition never reports rejected metadata.
//
// Unchanged conditions cost no request and no phase observation. Patches
// carry the resourceVersion, so any write since our read (another status
// writer, a label change or a recreated namespace) conflicts and is retried
// from a fresh read instead of being overwritten.
func (r *Manager) publishNamespaceConditions(ctx context.Context, log logr.Logger, ns *corev1.Namespace) error {
	if meta.HasNamespaceCondition(ns.Status.Conditions, namespaceCordonedCondition(ns)) {
		return nil
	}

	return r.runPhase(log, "namespace_conditions", func() error {
		current := ns

		return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			if current == nil {
				current = &corev1.Namespace{}
				if err := r.namespaceProvisioningReader().Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
					return client.IgnoreNotFound(err)
				}

				// A recreated or terminating namespace is not the one we reconciled.
				if current.UID != ns.UID || current.DeletionTimestamp != nil {
					return nil
				}
			}

			cordoned := namespaceCordonedCondition(current)
			if meta.HasNamespaceCondition(current.Status.Conditions, cordoned) {
				return nil
			}

			base := current
			current = nil

			updated := base.DeepCopy()
			meta.SetNamespaceCondition(&updated.Status.Conditions, cordoned)

			return client.IgnoreNotFound(r.Status().Patch(ctx, updated, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
		})
	})
}

func namespaceCordonedCondition(ns *corev1.Namespace) corev1.NamespaceCondition {
	return meta.NewNamespaceCordonedCondition(ns.Labels[meta.CordonedLabel] == meta.ValueTrue)
}
