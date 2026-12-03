// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package ruleengine

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/projectcapsule/capsule/pkg/api/rules"
)

func TestValidateDeviceClassRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		matches []rules.ClassMatch
		want    string
	}{
		{name: "omitted"},
		{name: "template name", matches: []rules.ClassMatch{{Exact: []string{"{{ .tenant.metadata.name }}-gpu"}}}},
		{name: "names", matches: []rules.ClassMatch{{Exact: []string{"gpu.example.com"}}}},
		{name: "explicit match all", matches: []rules.ClassMatch{{Selector: &metav1.LabelSelector{}}}},
		{name: "regex", matches: []rules.ClassMatch{{Expression: "^gpu-", Negate: true}}},
		{name: "empty matcher", matches: []rules.ClassMatch{{}}, want: "at least one of"},
		{name: "invalid regex", matches: []rules.ClassMatch{{Expression: "["}}, want: ".exp"},
		{name: "blank regex", matches: []rules.ClassMatch{{Expression: " "}}, want: ".exp must not be blank"},
		{name: "invalid name", matches: []rules.ClassMatch{{Exact: []string{"INVALID/CLASS"}}}, want: ".exact"},
		{name: "empty name", matches: []rules.ClassMatch{{Exact: []string{""}}}, want: ".exact"},
		{name: "too many names", matches: []rules.ClassMatch{{Exact: slices.Repeat([]string{"gpu"}, 65)}}, want: "at most 64"},
		{name: "too long expression", matches: []rules.ClassMatch{{Expression: strings.Repeat("x", 4097)}}, want: "4096"},
		{name: "too many matchers", matches: slices.Repeat([]rules.ClassMatch{{Exact: []string{"gpu"}}}, 65), want: "at most 64"},
		{name: "invalid selector", matches: []rules.ClassMatch{{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "tenant", Operator: "Other"}}}}}, want: ".selector"},
		{name: "negate without name", matches: []rules.ClassMatch{{Negate: true, Selector: &metav1.LabelSelector{}}}, want: "negate requires"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Devices: rules.NamespaceRuleEnforceDevicesBody{Classes: rules.DeviceClassEnforcement{Device: tc.matches}}}}
			err := ValidateRuleStatusBody(nil, []*rules.NamespaceRuleBodyNamespace{body})
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
				require.ErrorContains(t, err, "rules[0].enforce.devices.classes")
			}
		})
	}
}
