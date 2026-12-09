// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"context"
	"fmt"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	caperrors "github.com/projectcapsule/capsule/pkg/api/errors"
	ad "github.com/projectcapsule/capsule/pkg/runtime/admission"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
	"github.com/projectcapsule/capsule/pkg/tenant"
	"github.com/projectcapsule/capsule/pkg/users"
)

type quotaHandler struct{}

// namespaceLedgerBackoff matches the custom quota ledgers: concurrent creates
// in one Tenant conflict on its ledger and must outlast each other.
var namespaceLedgerBackoff = wait.Backoff{
	Steps:    8,
	Duration: 10 * time.Millisecond,
	Factor:   1.6,
	Jitter:   0.2,
}

func QuotaHandler() handlers.TypedHandlerWithTenantUser[*corev1.Namespace] {
	return &quotaHandler{}
}

func (h *quotaHandler) OnCreate(
	c client.Client,
	reader client.Reader,
	_ users.AdmissionUser,
	ns *corev1.Namespace,
	_ admission.Decoder,
	recorder events.EventRecorder,
	tnt *capsulev1beta2.Tenant,
) handlers.Func {
	return func(ctx context.Context, req admission.Request) *admission.Response {
		if resp := h.handle(ctx, req, reader, recorder, ns, tnt); resp != nil {
			return resp
		}

		return h.reserve(ctx, req, c, reader, recorder, ns, tnt)
	}
}

func (h *quotaHandler) OnDelete(
	client.Client,
	client.Reader,
	users.AdmissionUser,
	*corev1.Namespace,
	admission.Decoder,
	events.EventRecorder,
	*capsulev1beta2.Tenant,
) handlers.Func {
	return func(context.Context, admission.Request) *admission.Response {
		return nil
	}
}

func (h *quotaHandler) OnUpdate(
	_ client.Client,
	reader client.Reader,
	_ users.AdmissionUser,
	ns *corev1.Namespace,
	_ *corev1.Namespace,
	_ admission.Decoder,
	recorder events.EventRecorder,
	tnt *capsulev1beta2.Tenant,
) handlers.Func {
	return func(ctx context.Context, req admission.Request) *admission.Response {
		return h.handle(ctx, req, reader, recorder, ns, tnt)
	}
}

// reserve takes a slot of the Tenant's Namespace quota in its QuantityLedger.
// The status count alone lags behind concurrent creates: each of them could
// see a free slot. Ledger writes are serialized by optimistic concurrency, so
// only as many creates as there are free slots get a reservation.
func (h *quotaHandler) reserve(
	ctx context.Context,
	req admission.Request,
	c client.Client,
	reader client.Reader,
	recorder events.EventRecorder,
	ns *corev1.Namespace,
	tnt *capsulev1beta2.Tenant,
) *admission.Response {
	if !tnt.HasNamespaceQuota() {
		return nil
	}

	quota := int64(*tnt.Spec.NamespaceOptions.Quota)
	allowed := true

	err := retry.RetryOnConflict(namespaceLedgerBackoff, func() error {
		// Each attempt must see what the previous conflict was about: read
		// past the request-scoped cache the router may wrap the reader in.
		ledger := &capsulev1beta2.QuantityLedger{}
		if err := reader.Get(ctx, tenant.NamespaceLedgerKey(tnt), ledger, &client.GetOptions{}); err != nil {
			return err
		}

		// Not provisioned or not counted yet (first quota, upgrade): the
		// status check above is all there is until the controller catches up.
		if !tenant.NamespaceLedgerReady(ledger) {
			return nil
		}

		var changed bool

		allowed, changed = tenant.ReserveNamespace(ledger, quota, string(req.UID), ns.Name, time.Now())
		if !changed || (req.DryRun != nil && *req.DryRun) {
			return nil
		}

		return c.Status().Update(ctx, ledger)
	})

	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		resp := admission.Errored(http.StatusInternalServerError, fmt.Errorf("cannot reserve a slot of the namespace quota: %w", err))

		return &resp
	case !allowed:
		recorder.LabeledEvent(
			ns,
			corev1.EventTypeWarning,
			events.ReasonOverprovision,
			events.ActionValidationDenied,
			"namespace cannot be attached, quota exceeded for the elected tenant",
		).
			WithRelated(tnt).
			WithTenantLabel(tnt).
			WithRequestAnnotations(req).
			Emit(ctx)

		return ad.Deny(caperrors.NewNamespaceQuotaExceededError().Error())
	}

	return nil
}

func (h *quotaHandler) handle(
	ctx context.Context,
	req admission.Request,
	c client.Reader,
	recorder events.EventRecorder,
	ns *corev1.Namespace,
	tnt *capsulev1beta2.Tenant,
) *admission.Response {
	if tnt.IsFull() {
		// Checking if the Namespace already exists.
		// If this is the case, no need to return the quota exceeded error:
		// the Kubernetes API Server will return an AlreadyExists error,
		// adhering more to the native Kubernetes experience.
		if err := c.Get(ctx, types.NamespacedName{Name: ns.Name}, &corev1.Namespace{}); err == nil {
			return nil
		}

		recorder.LabeledEvent(
			ns,
			corev1.EventTypeWarning,
			events.ReasonOverprovision,
			events.ActionValidationDenied,
			"namespace cannot be attached, quota exceeded for the elected tenant",
		).
			WithRelated(tnt).
			WithTenantLabel(tnt).
			WithRequestAnnotations(req).
			Emit(ctx)

		return ad.Deny(caperrors.NewNamespaceQuotaExceededError().Error())
	}

	return nil
}
