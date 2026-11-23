// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
)

func TestSyncNamespaceQuotaLedgerFollowsTheQuota(t *testing.T) {
	t.Setenv("NAMESPACE", "capsule-system")

	scheme := runtime.NewScheme()
	if err := capsulev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	tnt := &capsulev1beta2.Tenant{
		Name: "tenant-a", UID: types.UID("tenant-uid"),
		Spec: capsulev1beta2.TenantSpec{NamespaceOptions: &capsulev1beta2.NamespaceOptions{Quota: ptr.To[int32](2)}},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tnt).Build()
	manager := &Manager{Client: cl}
	key := client.ObjectKey{Namespace: "capsule-system", Name: tnt.GetNamespaceLedgerName()}

	if err := manager.syncNamespaceQuotaLedger(context.Background(), tnt); err != nil {
		t.Fatalf("syncNamespaceQuotaLedger() error = %v", err)
	}

	ledger := &capsulev1beta2.QuantityLedger{}
	if err := cl.Get(context.Background(), key, ledger); err != nil {
		t.Fatalf("get ledger: %v", err)
	}

	want := capsulev1beta2.QuantityLedgerTargetRef{APIGroup: capsulev1beta2.GroupVersion.Group, Kind: "Tenant", Name: "tenant-a", UID: "tenant-uid"}
	if ledger.Spec.TargetRef != want {
		t.Errorf("targetRef = %+v, want %+v", ledger.Spec.TargetRef, want)
	}

	if owner := metav1.GetControllerOf(ledger); owner == nil || owner.UID != tnt.UID || owner.Kind != "Tenant" {
		t.Errorf("controller reference = %+v, want the Tenant", owner)
	}

	if ledger.Labels[meta.NewTenantLabel] != "tenant-a" || ledger.Labels[meta.NewManagedByCapsuleLabel] != meta.ValueController {
		t.Errorf("labels = %v", ledger.Labels)
	}

	// idempotent
	if err := manager.syncNamespaceQuotaLedger(context.Background(), tnt); err != nil {
		t.Fatalf("second syncNamespaceQuotaLedger() error = %v", err)
	}

	// quota removed: the ledger goes away, and a second pass is a no-op
	tnt.Spec.NamespaceOptions.Quota = nil
	for range 2 {
		if err := manager.syncNamespaceQuotaLedger(context.Background(), tnt); err != nil {
			t.Fatalf("syncNamespaceQuotaLedger() without quota error = %v", err)
		}
	}

	if err := cl.Get(context.Background(), key, &capsulev1beta2.QuantityLedger{}); !apierrors.IsNotFound(err) {
		t.Errorf("ledger after the quota was removed: err = %v, want NotFound", err)
	}
}

func TestNamespaceLedgerNameIsBoundToTheTenantUID(t *testing.T) {
	t.Parallel()

	a := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "uid-1"}
	recreated := &capsulev1beta2.Tenant{Name: "tenant-a", UID: "uid-2"}

	if a.GetNamespaceLedgerName() == recreated.GetNamespaceLedgerName() {
		t.Error("a recreated Tenant must not reuse the previous Tenant's ledger")
	}

	if a.GetNamespaceLedgerName() != a.GetNamespaceLedgerName() {
		t.Error("ledger name must be deterministic")
	}
}
