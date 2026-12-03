// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/projectcapsule/capsule/pkg/api/runtime"
)

// HasNameMatch reports whether exact or exp is set.
func (m ClassMatch) HasNameMatch() bool {
	return len(m.Exact) > 0 || m.Expression != ""
}

// HasSelector reports whether matching reads the labels of the class object.
func (m ClassMatch) HasSelector() bool {
	return m.Selector != nil
}

// NameMatch returns exact and exp as an expression match for the shared regex cache.
func (m ClassMatch) NameMatch() runtime.ExpressionMatch {
	return runtime.ExpressionMatch{Expression: m.Expression, Negate: m.Negate, Exact: m.Exact}
}

func (m ClassMatch) Describe() string {
	parts := make([]string, 0, 2)

	if m.HasNameMatch() {
		parts = append(parts, runtime.DescribeExpressionMatch(m.NameMatch()))
	}

	if m.HasSelector() {
		parts = append(parts, "selector: "+metav1.FormatLabelSelector(m.Selector))
	}

	return strings.Join(parts, "; ")
}

// ClassesToMatch returns the entries of a rule to match against a class
// name. The entries of an allow or deny rule are ORed, so the first one that
// matches the name decides the rule: matching the others could only read the
// class object for nothing, and a failed read would turn the decision into a
// server error. Audit rules keep every entry, since each match is recorded.
func ClassesToMatch(action ActionType, classes []ClassMatch, matcher runtime.ExpressionRegexMatcher, name string) []ClassMatch {
	if action.OrDefault() == ActionTypeAudit {
		return classes
	}

	for i, match := range classes {
		if !match.HasNameMatch() {
			continue
		}

		matched, err := match.NameMatch().MatchesWithExpressionMatcher(matcher, name)
		if err != nil {
			// Matching every entry reports the invalid expression.
			return classes
		}

		if matched {
			return classes[i : i+1]
		}
	}

	return classes
}
