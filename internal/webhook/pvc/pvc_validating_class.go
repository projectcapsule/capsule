// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package pvc

import (
	"context"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/webhook/utils"
	"github.com/projectcapsule/capsule/pkg/api/errors"
	ad "github.com/projectcapsule/capsule/pkg/runtime/admission"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
)

type persistentVolumeValidatingClass struct{}

func PersistentVolumeValidatingClass() handlers.TypedHandlerWithTenant[*corev1.PersistentVolumeClaim] {
	return &persistentVolumeValidatingClass{}
}

func (h *persistentVolumeValidatingClass) OnCreate(
	_ client.Client,
	reader client.Reader,
	pvc *corev1.PersistentVolumeClaim,
	decoder admission.Decoder,
	recorder events.EventRecorder,
	tnt *capsulev1beta2.Tenant,
) handlers.Func {
	return func(ctx context.Context, req admission.Request) *admission.Response {
		if tnt.Spec.StorageClasses == nil {
			return nil
		}

		// The API server doesn't require the beta annotation to match
		// spec.storageClassName on creation, and Kubernetes uses the annotation.
		if class, ok := pvc.GetAnnotations()[corev1.BetaStorageClassAnnotation]; ok &&
			pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != class {
			err := errors.NewStorageClassMismatch(class, *pvc.Spec.StorageClassName)

			recorder.LabeledEvent(
				pvc,
				corev1.EventTypeWarning,
				events.ReasonForbiddenStorageClass,
				events.ActionValidationDenied,
				err.Error(),
			).
				WithRelated(tnt).
				WithTenantLabel(tnt).
				WithRequestAnnotations(req).
				Emit(ctx)

			return ad.Deny(err.Error())
		}

		storageClass := effectiveStorageClass(pvc)

		if storageClass == nil {
			recorder.LabeledEvent(
				pvc,
				corev1.EventTypeWarning,
				events.ReasonMissingStorageClass,
				events.ActionValidationDenied,
				"persistentvolume must provide a storageclass",
			).
				WithRelated(tnt).
				WithTenantLabel(tnt).
				WithRequestAnnotations(req).
				Emit(ctx)

			return ad.Deny(errors.NewStorageClassNotValid(*tnt.Spec.StorageClasses).Error())
		}

		return validateStorageClass(ctx, reader, pvc, recorder, tnt, *storageClass)
	}
}

func (h *persistentVolumeValidatingClass) OnUpdate(
	_ client.Client,
	reader client.Reader,
	oldPVC *corev1.PersistentVolumeClaim,
	pvc *corev1.PersistentVolumeClaim,
	_ admission.Decoder,
	recorder events.EventRecorder,
	tnt *capsulev1beta2.Tenant,
) handlers.Func {
	return func(ctx context.Context, _ admission.Request) *admission.Response {
		if tnt.Spec.StorageClasses == nil {
			return nil
		}

		// The beta annotation is immutable, but Kubernetes lets anyone allowed
		// to update the claim set spec.storageClassName when it has no class.
		// Validate the class only when it changes, so that updates of claims
		// admitted earlier don't depend on the current allow-list.
		storageClass := effectiveStorageClass(pvc)
		if storageClass == nil {
			return nil
		}

		if previous := effectiveStorageClass(oldPVC); previous != nil && *previous == *storageClass {
			return nil
		}

		return validateStorageClass(ctx, reader, pvc, recorder, tnt, *storageClass)
	}
}

func (h *persistentVolumeValidatingClass) OnDelete(
	client.Client,
	client.Reader,
	*corev1.PersistentVolumeClaim,
	admission.Decoder,
	events.EventRecorder,
	*capsulev1beta2.Tenant,
) handlers.Func {
	return func(context.Context, admission.Request) *admission.Response {
		return nil
	}
}

// effectiveStorageClass returns the class Kubernetes uses for the claim, as
// k8s.io/component-helpers/storage/volume.GetPersistentVolumeClaimClass
// resolves it: the deprecated beta annotation takes precedence over
// spec.storageClassName. It returns nil when the claim names no class.
func effectiveStorageClass(pvc *corev1.PersistentVolumeClaim) *string {
	if pvc == nil {
		return nil
	}

	if class, ok := pvc.GetAnnotations()[corev1.BetaStorageClassAnnotation]; ok {
		return &class
	}

	return pvc.Spec.StorageClassName
}

// validateStorageClass checks the class against the Tenant's allow-list. The
// StorageClass is only read when its name matches no entry and the allow-list
// selects classes by label.
func validateStorageClass(
	ctx context.Context,
	reader client.Reader,
	pvc *corev1.PersistentVolumeClaim,
	recorder events.EventRecorder,
	tnt *capsulev1beta2.Tenant,
	storageClass string,
) *admission.Response {
	allowed := tnt.Spec.StorageClasses

	if allowed.MatchDefault(storageClass) || allowed.Match(storageClass) {
		return nil
	}

	if storageClass != "" && (len(allowed.MatchExpressions) > 0 || len(allowed.MatchLabels) > 0) {
		storageClassObj, err := utils.GetStorageClassByName(ctx, reader, storageClass)
		if err != nil && !apierrors.IsNotFound(err) {
			response := admission.Errored(http.StatusInternalServerError, err)

			return &response
		}

		// A StorageClass that doesn't exist never matches the selector.
		if storageClassObj != nil && allowed.SelectorMatch(storageClassObj) {
			return nil
		}
	}

	recorder.Eventf(
		pvc,
		tnt,
		corev1.EventTypeWarning,
		events.ReasonForbiddenStorageClass,
		events.ActionValidationDenied,
		"StorageClass %s is forbidden for the Tenant %s", storageClass, tnt.GetName())

	return ad.Deny(errors.NewStorageClassForbidden(storageClass, *allowed).Error())
}
