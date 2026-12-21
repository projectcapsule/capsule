// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	webhookutils "github.com/projectcapsule/capsule/pkg/runtime/webhook/utils"
	"github.com/projectcapsule/capsule/pkg/tenant"
	"github.com/projectcapsule/capsule/pkg/users"
)

func quotaFixture(t *testing.T, quota int32, committed ...string) (client.Client, *capsulev1beta2.Tenant) {
	t.Helper()
	t.Setenv("NAMESPACE", "capsule-system")

	scheme := runtime.NewScheme()
	if err := capsulev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	tnt := &capsulev1beta2.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", UID: "tenant-uid"},
		Spec:       capsulev1beta2.TenantSpec{NamespaceOptions: &capsulev1beta2.NamespaceOptions{Quota: ptr.To(quota)}},
		Status:     capsulev1beta2.TenantStatus{Namespaces: committed},
	}

	key := tenant.NamespaceLedgerKey(tnt)
	ledger := &capsulev1beta2.QuantityLedger{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}

	if _, err := tenant.SettleNamespaceLedger(ledger, committed, nil, time.Now()); err != nil {
		t.Fatal(err)
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(tnt, ledger).
		WithStatusSubresource(&capsulev1beta2.QuantityLedger{}).
		Build()

	return cl, tnt
}

func createRequest(name string) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID:       types.UID("req-" + name),
		Operation: admissionv1.Create,
		Name:      name,
	}}
}

func TestQuotaHandlerAdmitsConcurrentCreatesUpToTheQuota(t *testing.T) {
	// 1 committed Namespace, quota 3: 2 free slots for 20 concurrent creates.
	// The Tenant status says 1 for all of them, as it would before the
	// controller observes any of the new Namespaces.
	cl, tnt := quotaFixture(t, 3, "existing")
	recorder := events.NewEventRecorder(nil, logr.Discard(), nil, nil)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		allowed []string
	)

	for i := range 20 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ns-%02d", i)}}

			// as in production: several namespace handlers share one
			// request-scoped caching reader
			reader := webhookutils.NewRequestCachingReader(cl)

			resp := QuotaHandler().OnCreate(cl, reader, users.AdmissionUser{}, ns, nil, recorder, tnt.DeepCopy())(context.Background(), createRequest(ns.Name))
			if resp != nil && !resp.Allowed && resp.Result != nil && resp.Result.Code >= 500 {
				t.Errorf("%s: unexpected error response: %s", ns.Name, resp.Result.Message)
			}

			if resp == nil || resp.Allowed {
				mu.Lock()
				allowed = append(allowed, ns.Name)
				mu.Unlock()
			}
		}()
	}

	wg.Wait()

	if len(allowed) != 2 {
		t.Errorf("allowed %d creates %v, want 2", len(allowed), allowed)
	}

	ledger := &capsulev1beta2.QuantityLedger{}
	if err := cl.Get(context.Background(), tenant.NamespaceLedgerKey(tnt), ledger); err != nil {
		t.Fatal(err)
	}

	if len(ledger.Status.Reservations) != 2 || ledger.Status.Allocated.Value() != 3 {
		t.Errorf("ledger: %d reservations, allocated %s; want 2 and 3", len(ledger.Status.Reservations), ledger.Status.Allocated.String())
	}
}

func TestQuotaHandlerDryRunDoesNotReserve(t *testing.T) {
	cl, tnt := quotaFixture(t, 1)
	recorder := events.NewEventRecorder(nil, logr.Discard(), nil, nil)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "dry"}}
	req := createRequest(ns.Name)
	req.DryRun = ptr.To(true)

	if resp := QuotaHandler().OnCreate(cl, cl, users.AdmissionUser{}, ns, nil, recorder, tnt)(context.Background(), req); resp != nil && !resp.Allowed {
		t.Fatalf("dry run denied: %+v", resp.Result)
	}

	ledger := &capsulev1beta2.QuantityLedger{}
	if err := cl.Get(context.Background(), tenant.NamespaceLedgerKey(tnt), ledger); err != nil {
		t.Fatal(err)
	}

	if len(ledger.Status.Reservations) != 0 {
		t.Errorf("a dry run reserved %d slots", len(ledger.Status.Reservations))
	}
}

func TestQuotaHandlerWithoutALedgerFallsBackToTheStatus(t *testing.T) {
	cl, tnt := quotaFixture(t, 2, "existing")
	if err := cl.Delete(context.Background(), &capsulev1beta2.QuantityLedger{ObjectMeta: metav1.ObjectMeta{
		Namespace: tenant.NamespaceLedgerKey(tnt).Namespace, Name: tenant.NamespaceLedgerKey(tnt).Name,
	}}); err != nil {
		t.Fatal(err)
	}

	recorder := events.NewEventRecorder(nil, logr.Discard(), nil, nil)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "new"}}

	if resp := QuotaHandler().OnCreate(cl, cl, users.AdmissionUser{}, ns, nil, recorder, tnt)(context.Background(), createRequest(ns.Name)); resp != nil && !resp.Allowed {
		t.Fatalf("denied with a free slot and no ledger yet: %+v", resp.Result)
	}

	tnt.Status.Namespaces = []string{"existing", "new"}
	ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "third"}}

	if resp := QuotaHandler().OnCreate(cl, cl, users.AdmissionUser{}, ns, nil, recorder, tnt)(context.Background(), createRequest(ns.Name)); resp == nil || resp.Allowed {
		t.Fatal("a full Tenant must still be denied without a ledger")
	}
}
