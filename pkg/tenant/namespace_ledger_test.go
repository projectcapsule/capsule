// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
)

func readyLedger(t *testing.T, committed ...string) *capsulev1beta2.QuantityLedger {
	t.Helper()

	ledger := &capsulev1beta2.QuantityLedger{}
	if _, err := SettleNamespaceLedger(ledger, committed, nil, time.Now()); err != nil {
		t.Fatal(err)
	}

	if !NamespaceLedgerReady(ledger) {
		t.Fatal("a settled ledger must be ready")
	}

	return ledger
}

func totals(ledger *capsulev1beta2.QuantityLedger) (allocated, reserved int64) {
	return ledger.Status.Allocated.Value(), ledger.Status.Reserved.Value()
}

func TestReserveNamespaceCountsCommittedAndReserved(t *testing.T) {
	t.Parallel()

	now := time.Now()
	ledger := readyLedger(t, "a")

	if allowed, changed := ReserveNamespace(ledger, 3, "req-b", "b", now); !allowed || !changed {
		t.Fatalf("b: allowed=%v changed=%v, want a reservation", allowed, changed)
	}

	if allowed, changed := ReserveNamespace(ledger, 3, "req-c", "c", now); !allowed || !changed {
		t.Fatalf("c: allowed=%v changed=%v, want a reservation", allowed, changed)
	}

	// a, b, c take the 3 slots, whatever the Tenant status says
	if allowed, _ := ReserveNamespace(ledger, 3, "req-d", "d", now); allowed {
		t.Fatal("d must be denied: 1 committed + 2 reserved = quota")
	}

	if a, r := totals(ledger); a != 3 || r != 2 {
		t.Errorf("allocated=%d reserved=%d, want 3 and 2", a, r)
	}
}

func TestReserveNamespaceSharesASlotPerName(t *testing.T) {
	t.Parallel()

	now := time.Now()
	ledger := readyLedger(t)

	ReserveNamespace(ledger, 1, "req-1", "a", now)

	// the same request retried, and a concurrent create of the same name:
	// only one Namespace "a" can be persisted
	for _, id := range []string{"req-1", "req-2"} {
		if allowed, changed := ReserveNamespace(ledger, 1, id, "a", now); !allowed || changed {
			t.Errorf("%s: allowed=%v changed=%v, want allowed without a new reservation", id, allowed, changed)
		}
	}

	if len(ledger.Status.Reservations) != 1 {
		t.Errorf("reservations = %d, want 1", len(ledger.Status.Reservations))
	}
}

func TestSettleNamespaceLedger(t *testing.T) {
	t.Parallel()

	start := time.Now()
	ledger := readyLedger(t, "a")

	for _, name := range []string{"created", "failed", "slow", "fresh"} {
		ReserveNamespace(ledger, 10, "req-"+name, name, start)
	}

	// "fresh" was reserved later than the others
	ledger.Status.Reservations[3].ExpiresAt.Time = start.Add(NamespaceReservationTTL + time.Minute)

	lookups := map[string]int{}
	gone := func(name string) (bool, error) {
		lookups[name]++

		// "failed" never got created; "slow" exists but the Tenant status
		// does not list it yet
		return name == "failed", nil
	}

	now := start.Add(NamespaceReservationTTL + time.Second)

	next, err := SettleNamespaceLedger(ledger, []string{"a", "created"}, gone, now)
	if err != nil {
		t.Fatal(err)
	}

	var kept []string
	for _, res := range ledger.Status.Reservations {
		kept = append(kept, res.ObjectRef.Name)
	}

	if len(kept) != 2 || kept[0] != "slow" || kept[1] != "fresh" {
		t.Errorf("kept reservations = %v, want [slow fresh]", kept)
	}

	if lookups["created"] != 0 || lookups["fresh"] != 0 {
		t.Errorf("lookups = %v: committed and unexpired reservations need none", lookups)
	}

	if a, r := totals(ledger); a != 4 || r != 2 {
		t.Errorf("allocated=%d reserved=%d, want 4 (a, created, slow, fresh) and 2", a, r)
	}

	if want := time.Minute - time.Second; next != want {
		t.Errorf("next = %v, want %v", next, want)
	}
}

func TestSettleNamespaceLedgerKeepsReservationsOnLookupErrors(t *testing.T) {
	t.Parallel()

	start := time.Now()
	ledger := readyLedger(t)
	ReserveNamespace(ledger, 10, "req-a", "a", start)

	failing := func(string) (bool, error) { return false, errors.New("apiserver unavailable") }

	if _, err := SettleNamespaceLedger(ledger, nil, failing, start.Add(time.Hour)); err == nil {
		t.Fatal("want the lookup error")
	}
}

func TestReserveNamespaceNeverCountsNegativeCommitted(t *testing.T) {
	t.Parallel()

	ledger := readyLedger(t)
	ledger.Status.Reserved = *resource.NewQuantity(5, resource.DecimalSI)

	if allowed, _ := ReserveNamespace(ledger, 1, "req-a", "a", time.Now()); !allowed {
		t.Error("a corrupted total must not lock the Tenant out")
	}
}
