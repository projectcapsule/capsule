// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
)

// NamespaceReservationTTL is how long a reservation is trusted on its own. After
// it, the controller releases the reservation only once the Namespace is
// confirmed absent, so a slow informer never frees a slot that is in use.
const NamespaceReservationTTL = 2 * time.Minute

// NamespaceLedgerKey is the QuantityLedger coordinating the Tenant's Namespace quota.
func NamespaceLedgerKey(tnt *capsulev1beta2.Tenant) types.NamespacedName {
	return types.NamespacedName{Namespace: configuration.ControllerNamespace(), Name: tnt.GetNamespaceLedgerName()}
}

// NamespaceLedgerReady reports whether the controller has recorded the Tenant's
// Namespaces in the ledger, so admission can count on it.
func NamespaceLedgerReady(ledger *capsulev1beta2.QuantityLedger) bool {
	return meta.IsStatusConditionTrue(ledger.Status.Conditions, meta.ReadyCondition)
}

// ReserveNamespace takes a slot of the quota for the Namespace name on behalf of
// the admission request id. Committed Namespaces are those the controller
// recorded (Allocated minus Reserved); every reservation it has not settled yet
// still counts. It reports whether the Namespace fits, and whether the ledger
// changed and must be written.
func ReserveNamespace(
	ledger *capsulev1beta2.QuantityLedger,
	quota int64,
	id string,
	name string,
	now time.Time,
) (allowed bool, changed bool) {
	for _, res := range ledger.Status.Reservations {
		// a retried request, or a concurrent create of the same name: only one
		// of them can be persisted, so they share one slot
		if res.ID == id || res.ObjectRef.Name == name {
			return true, false
		}
	}

	committed := committedNamespaces(ledger)
	if committed+int64(len(ledger.Status.Reservations))+1 > quota {
		return false, false
	}

	at := metav1.NewTime(now)
	expires := metav1.NewTime(now.Add(NamespaceReservationTTL))
	ledger.Status.Reservations = append(ledger.Status.Reservations, capsulev1beta2.QuantityLedgerReservation{
		ID:        id,
		Usage:     *resource.NewQuantity(1, resource.DecimalSI),
		ObjectRef: capsulev1beta2.QuantityLedgerObjectRef{APIVersion: "v1", Kind: "Namespace", Name: name},
		CreatedAt: at,
		UpdatedAt: at,
		ExpiresAt: &expires,
	})
	setNamespaceLedgerTotals(ledger, committed)

	return true, true
}

// SettleNamespaceLedger records the Tenant's committed Namespaces and releases
// the reservations they settle: a reservation whose Namespace is committed, or
// whose TTL passed and whose Namespace does not exist (gone(name) is true). It
// returns how long until the next reservation expires, 0 if none.
func SettleNamespaceLedger(
	ledger *capsulev1beta2.QuantityLedger,
	committed []string,
	gone func(name string) (bool, error),
	now time.Time,
) (next time.Duration, err error) {
	inTenant := make(map[string]struct{}, len(committed))
	for _, name := range committed {
		inTenant[name] = struct{}{}
	}

	kept := ledger.Status.Reservations[:0:0]

	for _, res := range ledger.Status.Reservations {
		if _, ok := inTenant[res.ObjectRef.Name]; ok {
			continue
		}

		if res.ExpiresAt != nil && !now.Before(res.ExpiresAt.Time) {
			absent, err := gone(res.ObjectRef.Name)
			if err != nil {
				return 0, err
			}

			if absent {
				continue
			}
		} else if res.ExpiresAt != nil {
			if d := res.ExpiresAt.Sub(now); next == 0 || d < next {
				next = d
			}
		}

		kept = append(kept, res)
	}

	ledger.Status.Reservations = kept
	setNamespaceLedgerTotals(ledger, int64(len(inTenant)))
	ledger.Status.Conditions.UpdateConditionByType(meta.NewReadyCondition(ledger))

	return next, nil
}

func committedNamespaces(ledger *capsulev1beta2.QuantityLedger) int64 {
	committed := ledger.Status.Allocated.Value() - ledger.Status.Reserved.Value()
	if committed < 0 {
		return 0
	}

	return committed
}

func setNamespaceLedgerTotals(ledger *capsulev1beta2.QuantityLedger, committed int64) {
	reserved := int64(len(ledger.Status.Reservations))
	ledger.Status.Reserved = *resource.NewQuantity(reserved, resource.DecimalSI)
	ledger.Status.Allocated = *resource.NewQuantity(committed+reserved, resource.DecimalSI)
}
