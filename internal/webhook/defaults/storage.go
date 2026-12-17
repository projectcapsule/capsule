// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package defaults

import (
	"context"
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/webhook/utils"
	caperrors "github.com/projectcapsule/capsule/pkg/api/errors"
	ad "github.com/projectcapsule/capsule/pkg/runtime/admission"
	"github.com/projectcapsule/capsule/pkg/tenant"
)

func mutatePVCDefaults(
	ctx context.Context,
	req admission.Request,
	c client.Client,
	decoder admission.Decoder,
	namespace string,
	options ...classRuleOptions,
) *admission.Response {
	var err error

	pvc := &corev1.PersistentVolumeClaim{}
	if err = decoder.Decode(req, pvc); err != nil {
		return ad.ErroredResponse(err)
	}

	// Kubernetes uses the class of the deprecated beta annotation before
	// spec.storageClassName, and its DefaultStorageClass admission plugin leaves
	// such claims unchanged. Do the same, so that the class the claim requests
	// is the one validated, instead of a default that Kubernetes would ignore.
	if _, ok := pvc.GetAnnotations()[corev1.BetaStorageClassAnnotation]; ok {
		return nil
	}

	pvc.SetNamespace(namespace)

	var tnt *capsulev1beta2.Tenant

	tnt, err = tenant.TenantByStatusNamespace(ctx, c, pvc.Namespace)
	if err != nil {
		return ad.ErroredResponse(err)
	}

	if tnt == nil {
		return nil
	}

	allowed := tnt.Spec.StorageClasses

	if allowed == nil || allowed.Default == "" {
		return nil
	}

	// A namespace profile with StorageClass mutations owns defaulting. Keeping
	// the legacy fallback out of that profile makes both webhook orders agree,
	// including merge rules and native defaults. Legacy allowlists still apply.
	if len(options) > 0 {
		configured, err := classRules(ctx, req, c, pvc.Namespace, tnt, options[0])
		if err != nil {
			return ad.ErroredResponse(err)
		}

		if configured.storage {
			return nil
		}
	}

	var mutate bool

	var csc *storagev1.StorageClass

	if storageClassName := pvc.Spec.StorageClassName; storageClassName != nil && *storageClassName != allowed.Default {
		csc, err = utils.GetStorageClassByName(ctx, c, *storageClassName)
		if err != nil && !k8serrors.IsNotFound(err) {
			return ad.Deny(caperrors.NewStorageClassError(*storageClassName, err).Error())
		}
	} else {
		mutate = true
	}

	if mutate = mutate || (utils.IsDefaultStorageClass(csc) && csc.GetName() != allowed.Default); !mutate {
		return nil
	}

	pvc.Spec.StorageClassName = &tnt.Spec.StorageClasses.Default

	// Marshal Manifest
	marshaled, err := json.Marshal(pvc)
	if err != nil {
		return ad.ErroredResponse(err)
	}

	response := admission.PatchResponseFromRaw(req.Object.Raw, marshaled)

	return &response
}
