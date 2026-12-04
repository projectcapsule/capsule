// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package defaults

import (
	"context"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/webhook/ingress"
	"github.com/projectcapsule/capsule/internal/webhook/utils"
	"github.com/projectcapsule/capsule/pkg/ruleengine"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/tenant"
)

// A configured class mutation owns defaulting for its family, even if its
// condition does not match. Resolve the effective audience/namespace profile
// once so Pod priority and runtime defaults remain independent.
type classRuleProfile struct{ storage, priority, runtime, ingress, gateway bool }

type classRuleOptions struct {
	reader client.Reader
	cfg    configuration.Configuration
}

func classRules(ctx context.Context, req admission.Request, c client.Client, namespaceName string, tnt *capsulev1beta2.Tenant, options classRuleOptions) (classRuleProfile, error) {
	if req.SubResource != "" {
		return classRuleProfile{}, nil
	}

	if req.Operation != admissionv1.Create {
		// Ingress and Gateway class mutations also run on main-resource updates.
		_, supported := ingress.ClassTypeForGVK(schema.GroupVersionKind(req.Kind))
		if req.Operation != admissionv1.Update || !supported {
			return classRuleProfile{}, nil
		}
	}

	// Use the same effective profile as the rules mutator, including while a
	// removed Tenant rule is still published in an observed RuleStatus. A
	// Tenant-only negative gate would make webhook order decide the default.
	reader := utils.NewRequestCachingReader(options.reader)

	namespace := &corev1.Namespace{}

	if err := reader.Get(ctx, types.NamespacedName{Name: namespaceName}, namespace); err != nil {
		return classRuleProfile{}, err
	}

	current, err := tenant.ResolveNamespaceTenant(ctx, reader, namespace)
	if err != nil {
		return classRuleProfile{}, err
	}

	refs := tenant.TenantOwnerReferences(namespace)
	if current == nil || current.Name != tnt.Name || current.UID != tnt.UID || len(refs) != 1 || refs[0].UID != current.UID {
		return classRuleProfile{}, fmt.Errorf("namespace tenant ownership changed during class defaulting")
	}

	bodies, err := tenant.GetNamespaceRuleBodies(ctx, reader, c.Scheme(), namespaceName, current)
	if err != nil {
		return classRuleProfile{}, err
	}

	bodies, err = ruleengine.FilterNamespaceRulesByAudience(ctx, c, options.cfg, current, req, bodies)
	if err != nil {
		return classRuleProfile{}, err
	}

	profile := classRuleProfile{}

	for _, body := range bodies {
		if body == nil {
			continue
		}

		for _, mutation := range body.Mutate {
			profile.storage = profile.storage || mutation.Storage.Classes.Storage != ""
			profile.priority = profile.priority || mutation.Workloads.Classes.Priority != ""
			profile.runtime = profile.runtime || mutation.Workloads.Classes.Runtime != ""
			profile.ingress = profile.ingress || mutation.Ingress.Classes.Ingress != ""
			profile.gateway = profile.gateway || mutation.Ingress.Classes.Gateway != ""
		}
	}

	return profile, nil
}
