// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
)

const namespaceLedgerTargetKind = "Tenant"

// syncNamespaceQuotaLedger provisions the QuantityLedger coordinating the
// Tenant's Namespace quota, and deletes it once the Tenant has no quota.
func (r *Manager) syncNamespaceQuotaLedger(ctx context.Context, tnt *capsulev1beta2.Tenant) error {
	ledger := &capsulev1beta2.QuantityLedger{}
	ledger.Name = tnt.GetNamespaceLedgerName()
	ledger.Namespace = configuration.ControllerNamespace()

	if !tnt.HasNamespaceQuota() {
		return client.IgnoreNotFound(r.Delete(ctx, ledger))
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, ledger, func() error {
		ledgerLabels := ledger.GetLabels()
		if ledgerLabels == nil {
			ledgerLabels = map[string]string{}
		}

		ledgerLabels[meta.NewManagedByCapsuleLabel] = meta.ValueController
		ledgerLabels[meta.NewTenantLabel] = tnt.Name
		ledger.SetLabels(ledgerLabels)

		ledger.Spec.TargetRef = capsulev1beta2.QuantityLedgerTargetRef{
			APIGroup: capsulev1beta2.GroupVersion.Group,
			Kind:     namespaceLedgerTargetKind,
			Name:     tnt.Name,
			UID:      tnt.UID,
		}

		return controllerutil.SetControllerReference(tnt, ledger, r.Scheme())
	})
	if apierrors.IsAlreadyExists(err) {
		// created concurrently: the next reconcile updates it
		return nil
	}

	return err
}
