// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/tenant"
)

const namespaceLedgerTargetKind = "Tenant"

// syncNamespaceQuotaLedger provisions the QuantityLedger coordinating the
// Tenant's Namespace quota, records the Tenant's Namespaces in it and settles
// the reservations admission added, and deletes it once the Tenant has no
// quota. It returns when the next reservation expires, 0 if none.
func (r *Manager) syncNamespaceQuotaLedger(ctx context.Context, tnt *capsulev1beta2.Tenant) (time.Duration, error) {
	if err := r.ensureNamespaceQuotaLedger(ctx, tnt); err != nil || !tnt.HasNamespaceQuota() {
		return 0, err
	}

	return r.settleNamespaceQuotaLedger(ctx, tnt)
}

func (r *Manager) ensureNamespaceQuotaLedger(ctx context.Context, tnt *capsulev1beta2.Tenant) error {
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

func (r *Manager) settleNamespaceQuotaLedger(ctx context.Context, tnt *capsulev1beta2.Tenant) (next time.Duration, err error) {
	key := tenant.NamespaceLedgerKey(tnt)

	// A released reservation must not hide a Namespace being created: it is
	// only released once the API server, not the cache, says it is not ours.
	gone := func(name string) (bool, error) {
		ns := &corev1.Namespace{}
		if err := r.reader.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}

			return false, err
		}

		for _, owner := range ns.OwnerReferences {
			if owner.UID == tnt.UID {
				return false, nil
			}
		}

		return true, nil
	}

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		ledger := &capsulev1beta2.QuantityLedger{}
		if err := r.reader.Get(ctx, key, ledger); err != nil {
			// created concurrently: the next reconcile settles it
			return client.IgnoreNotFound(err)
		}

		before := ledger.Status.DeepCopy()

		next, err = tenant.SettleNamespaceLedger(ledger, tnt.Status.Namespaces, gone, time.Now())
		if err != nil {
			return err
		}

		if equality.Semantic.DeepEqual(before, &ledger.Status) {
			return nil
		}

		return r.Client.Status().Update(ctx, ledger)
	})

	return next, err
}
