// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/sanitize"
	"github.com/projectcapsule/capsule/pkg/runtime/selectors"
	"github.com/projectcapsule/capsule/pkg/template"
)

// GetNamespaceRuleBodies reads effective namespace rules, using the same
// namespace rendering fallback as admission wrappers when RuleStatus is absent
// or its status has not observed the current generation.
// The reader controls freshness; callers making admission decisions use the
// API reader (or its request-local caching wrapper).
func GetNamespaceRuleBodies(ctx context.Context, reader client.Reader, scheme *runtime.Scheme, namespace string, tnt *capsulev1beta2.Tenant) ([]*rules.NamespaceRuleBodyNamespace, error) {
	ns := &corev1.Namespace{Name: namespace}

	status, err := GetManagedRuleStatus(ctx, reader, ns)
	if err == nil && status.Status.ObservedGeneration == status.Generation {
		return status.Status.Rules, nil
	}

	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}

	if err := reader.Get(ctx, types.NamespacedName{Name: namespace}, ns); err != nil {
		return nil, err
	}

	return BuildNamespaceRuleBodyStatus(scheme, ns, tnt)
}

func GetManagedRuleStatus(
	ctx context.Context,
	c client.Reader,
	ns *corev1.Namespace,
) (*capsulev1beta2.RuleStatus, error) {
	obj := &capsulev1beta2.RuleStatus{}

	err := c.Get(ctx, types.NamespacedName{Name: meta.NameForManagedRuleStatus(), Namespace: ns.GetName()}, obj)
	if err != nil {
		return nil, err
	}

	return obj, err
}

// BuildNamespaceRuleBodyStatus returns the aggregated rule bodies that apply to ns.
// - Rules with nil NamespaceSelector match all namespaces.
// - Matching rules are returned in the order they appear in tnt.Spec.Rules.
// - Order is important because registry/QoS evaluation uses "later allow/deny wins" semantics.
func BuildNamespaceRuleBodyStatus(
	scheme *runtime.Scheme,
	ns *corev1.Namespace,
	tnt *capsulev1beta2.Tenant,
) ([]*rules.NamespaceRuleBodyNamespace, error) {
	if tnt == nil || ns == nil {
		return nil, nil
	}

	nsLabels := labels.Set{}
	if ns.Labels != nil {
		nsLabels = labels.Set(ns.Labels)
	}

	selected := make([]*rules.NamespaceRuleBodyNamespace, 0, len(tnt.Spec.Rules))

	for i, rule := range tnt.Spec.Rules {
		if rule == nil {
			continue
		}

		if rule.NamespaceSelector != nil {
			matches, err := selectors.MatchesSelector(nsLabels, *rule.NamespaceSelector)
			if err != nil {
				return nil, fmt.Errorf("invalid namespaceSelector in rules[%d]: %w", i, err)
			}

			if !matches {
				continue
			}
		}

		body := rule.NamespaceRuleBodyNamespace
		if body == nil || (body.Enforce == nil && len(body.Mutate) == 0) {
			continue
		}

		statusBody := body.DeepCopy()
		// Quotas are Tenant-level inputs used to generate cluster-scoped
		// GlobalResourceQuotas. They are not evaluated from per-namespace
		// RuleStatus objects and must not be projected into them.
		statusBody.Quota = nil
		selected = append(selected, statusBody)
	}

	prepared, err := template.PrepareNamespaceRuleBodies(template.MissingKeyError, selected)
	if err != nil {
		return nil, fmt.Errorf("render namespace rule bodies: %w", err)
	}

	var templateContext map[string]any

	if prepared.NeedsContext() {
		templateOptions := sanitize.DefaultSanitizeOptions()
		templateOptions.StripStatus = false

		templateContext, err = NewTenantNamespaceContext(tnt, ns, scheme, templateOptions)
		if err != nil {
			return nil, fmt.Errorf("build namespace rule template context: %w", err)
		}
	}

	rendered, err := prepared.Render(templateContext)
	if err != nil {
		return nil, fmt.Errorf("render namespace rule bodies: %w", err)
	}

	out := make([]*rules.NamespaceRuleBodyNamespace, 0, len(rendered))

	for _, body := range rendered {
		if body == nil || (body.Enforce == nil && len(body.Mutate) == 0) {
			continue
		}

		body.Quota = nil
		out = append(out, body)
	}

	return out, nil
}
