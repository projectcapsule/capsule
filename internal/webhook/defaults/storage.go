// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package defaults

import (
	"context"
	"encoding/json"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/webhook/utils"
	caperrors "github.com/projectcapsule/capsule/pkg/api/errors"
	"github.com/projectcapsule/capsule/pkg/ruleengine"
	ad "github.com/projectcapsule/capsule/pkg/runtime/admission"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/tenant"
)

func mutatePVCDefaults(
	ctx context.Context,
	req admission.Request,
	c client.Client,
	decoder admission.Decoder,
	namespace string,
	options ...storageRuleOptions,
) *admission.Response {
	var err error

	pvc := &corev1.PersistentVolumeClaim{}
	if err = decoder.Decode(req, pvc); err != nil {
		return ad.ErroredResponse(err)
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
		configured, err := hasStorageRules(ctx, req, c, pvc.Namespace, tnt, options[0])
		if err != nil {
			return ad.ErroredResponse(err)
		}

		if configured {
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

type storageRuleOptions struct {
	reader client.Reader
	cfg    configuration.Configuration
}

func hasStorageRules(ctx context.Context, req admission.Request, c client.Client, namespaceName string, tnt *capsulev1beta2.Tenant, options storageRuleOptions) (bool, error) {
	if req.Operation != admissionv1.Create {
		return false, nil
	}

	// A cached Tenant can predate a newly configured namespace profile. Resolve
	// ownership and rules through the authoritative reader before deciding that
	// the legacy default is applicable.
	reader := utils.NewRequestCachingReader(options.reader)

	current := &capsulev1beta2.Tenant{}
	if err := reader.Get(ctx, types.NamespacedName{Name: tnt.Name}, current); err != nil {
		return false, err
	}

	if current.UID != tnt.UID {
		return false, fmt.Errorf("namespace tenant ownership changed during StorageClass defaulting")
	}

	relevant := false

	for _, body := range current.Spec.Rules {
		if body == nil || body.NamespaceRuleBodyNamespace == nil {
			continue
		}

		for _, mutation := range body.Mutate {
			relevant = relevant || mutation.Storage.Classes.Storage != ""
		}
	}

	if !relevant {
		return false, nil
	}

	namespace := &corev1.Namespace{}

	if err := reader.Get(ctx, types.NamespacedName{Name: namespaceName}, namespace); err != nil {
		return false, err
	}

	current, err := tenant.ResolveNamespaceTenant(ctx, reader, namespace)
	if err != nil {
		return false, err
	}

	refs := tenant.TenantOwnerReferences(namespace)
	if current == nil || current.Name != tnt.Name || current.UID != tnt.UID || len(refs) != 1 || refs[0].UID != current.UID {
		return false, fmt.Errorf("namespace tenant ownership changed during StorageClass defaulting")
	}

	bodies, err := tenant.GetNamespaceRuleBodies(ctx, reader, c.Scheme(), namespaceName, current)
	if err != nil {
		return false, err
	}

	bodies, err = ruleengine.FilterNamespaceRulesByAudience(ctx, c, options.cfg, current, req, bodies)
	if err != nil {
		return false, err
	}

	for _, body := range bodies {
		if body == nil {
			continue
		}

		for _, mutation := range body.Mutate {
			if mutation.Storage.Classes.Storage != "" {
				return true, nil
			}
		}
	}

	return false, nil
}
