// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package invalidator

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/api/runtime"
)

func (r *CacheInvalidator) rebuildRegexCache(ctx context.Context, log logr.Logger) error {
	ruleStatuses := &capsulev1beta2.RuleStatusList{}
	if err := r.List(ctx, ruleStatuses); err != nil {
		return err
	}

	log.V(5).Info("rebuilding regex cache",
		"regexesBefore", r.RegexCache.Stats(),
		"ruleStatuses", len(ruleStatuses.Items),
	)

	r.RegexCache.Reset()

	expressions := make(map[string]runtime.ExpressionRegex)

	for i := range ruleStatuses.Items {
		rs := &ruleStatuses.Items[i]

		collectRegexExpressionsFromNamespaceRules(expressions, rs.Spec)
		collectRegexExpressionsFromNamespaceRules(expressions, rs.Status.Rules)
	}

	for _, expr := range expressions {
		if _, _, err := r.RegexCache.GetOrCompile(expr); err != nil {
			return fmt.Errorf("build regex cache entry %q: %w", expr.Expression, err)
		}
	}

	log.V(5).Info("rebuilt regex cache",
		"uniqueExpressions", len(expressions),
		"regexesAfter", r.RegexCache.Stats(),
	)

	return nil
}

func collectRegexExpressionsFromNamespaceRules(
	set map[string]runtime.ExpressionRegex,
	r []*rules.NamespaceRuleBodyNamespace,
) {
	for _, rule := range r {
		collectRegexExpressionsFromNamespaceRule(set, rule)
	}
}

func collectRegexExpressionsFromNamespaceRule(
	set map[string]runtime.ExpressionRegex,
	rule *rules.NamespaceRuleBodyNamespace,
) {
	if rule == nil {
		return
	}

	if rule.Enforce == nil {
		return
	}

	// This visitor only collects immutable expressions and never returns an error.
	_ = rule.Enforce.Workloads.VisitPlacementExpressions(func(_ string, match *runtime.ExpressionMatch) error {
		if match != nil && match.Expression != "" {
			set[cache.HashRegex(match.ExpressionRegex)] = match.ExpressionRegex
		}

		return nil
	})

	for _, registry := range rule.Enforce.Workloads.Registries {
		expr := registry.ExpressionRegex
		if expr.Expression == "" {
			continue
		}

		set[cache.HashRegex(expr)] = expr
	}

	//nolint:staticcheck // Keep deprecated scheduler expressions warm after cache rebuilds.
	for _, schedulers := range [][]runtime.ExpressionMatch{rule.Enforce.Workloads.Placement.Schedulers, rule.Enforce.Workloads.Schedulers} {
		for _, scheduler := range schedulers {
			expr := scheduler.ExpressionRegex
			if expr.Expression == "" {
				continue
			}

			set[cache.HashRegex(expr)] = expr
		}
	}

	for _, classes := range [][]rules.ClassMatch{rule.Enforce.Storage.Classes.Storage, rule.Enforce.Storage.Classes.Snapshot, rule.Enforce.Storage.Classes.Attributes, rule.Enforce.Workloads.Classes.Priority, rule.Enforce.Workloads.Classes.Runtime} {
		for _, class := range classes {
			if class.Expression != "" {
				expr := class.NameMatch().ExpressionRegex
				set[cache.HashRegex(expr)] = expr
			}
		}
	}

	for _, profiles := range [][]rules.WorkloadSecurityProfileMatch{rule.Enforce.Workloads.Security.SeccompProfiles, rule.Enforce.Workloads.Security.AppArmorProfiles} {
		for _, profile := range profiles {
			for _, match := range profile.LocalhostProfiles {
				if match.Expression != "" {
					set[cache.HashRegex(match.ExpressionRegex)] = match.ExpressionRegex
				}
			}
		}
	}

	for _, classes := range [][]rules.ClassMatch{rule.Enforce.Devices.Classes.Device, rule.Enforce.Ingress.Classes.Ingress, rule.Enforce.Ingress.Classes.Gateway} {
		for _, match := range classes {
			if match.Expression != "" {
				expr := match.NameMatch().ExpressionRegex
				set[cache.HashRegex(expr)] = expr
			}
		}
	}

	for _, metadataRule := range rule.Enforce.Metadata {
		for selector := range metadataRule.Labels {
			expr := rules.MetadataKeyExpression(selector)
			set[cache.HashRegex(expr)] = expr
		}

		for selector := range metadataRule.Annotations {
			expr := rules.MetadataKeyExpression(selector)
			set[cache.HashRegex(expr)] = expr
		}
	}
}
