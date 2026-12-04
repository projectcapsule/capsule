// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package ruleengine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/projectcapsule/capsule/pkg/api/rules"
)

func TestValidateIngressClassRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		body rules.NamespaceRuleEnforceIngressBody
		want string
	}{
		{"names", rules.NamespaceRuleEnforceIngressBody{Classes: rules.IngressClassEnforcement{Ingress: []rules.ClassMatch{{Exact: []string{"edge"}}, {Expression: "^public-"}}, Gateway: []rules.ClassMatch{{Exact: []string{"edge"}}, {Expression: "^public-"}}}}, ""},
		{"labels", rules.NamespaceRuleEnforceIngressBody{Classes: rules.IngressClassEnforcement{Ingress: []rules.ClassMatch{{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "customer"}}}}}}, ""},
		{"class kind needs no types", rules.NamespaceRuleEnforceIngressBody{Classes: rules.IngressClassEnforcement{Ingress: []rules.ClassMatch{{Exact: []string{"edge"}}}, Gateway: []rules.ClassMatch{{Exact: []string{"edge"}}}}}, ""},
		{"hostname types do not gate class kinds", rules.NamespaceRuleEnforceIngressBody{Classes: rules.IngressClassEnforcement{Ingress: []rules.ClassMatch{{Exact: []string{"edge"}}}, Gateway: []rules.ClassMatch{{Exact: []string{"edge"}}}}}, ""},
		{"empty match", rules.NamespaceRuleEnforceIngressBody{Classes: rules.IngressClassEnforcement{Ingress: []rules.ClassMatch{{}}}}, "at least one of"},
		{"regex", rules.NamespaceRuleEnforceIngressBody{Classes: rules.IngressClassEnforcement{Ingress: []rules.ClassMatch{{Expression: "("}}}}, "classes.ingress[0].exp"},
		{"bad selector", rules.NamespaceRuleEnforceIngressBody{Classes: rules.IngressClassEnforcement{Gateway: []rules.ClassMatch{{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "env", Operator: "Invalid"}}}}}}}, "matchExpressions"},
		{"too many", rules.NamespaceRuleEnforceIngressBody{Classes: rules.IngressClassEnforcement{Gateway: make([]rules.ClassMatch, 65)}}, "at most 64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Ingress: tc.body}}
			before := body.DeepCopy()
			err := ValidateRuleStatusBody(nil, []*rules.NamespaceRuleBodyNamespace{body})
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
			require.Equal(t, before, body)
		})
	}
}

func TestValidateIngressClassMutations(t *testing.T) {
	for _, family := range []string{"ingress", "gateway"} {
		for _, tc := range []struct{ name, value, want string }{
			{"name", "edge", ""}, {"template", "{{ .tenant.metadata.name }}-edge", ""}, {"invalid", "bad/name", "invalid class name"}, {"oversized", strings.Repeat("a", 4097), "at most 4096"},
		} {
			t.Run(family+"/"+tc.name, func(t *testing.T) {
				classes := rules.IngressClassMutation{}
				if family == "ingress" {
					classes.Ingress = tc.value
				} else {
					classes.Gateway = tc.value
				}
				body := &rules.NamespaceRuleBodyNamespace{Mutate: []rules.NamespaceRuleMutation{{Ingress: rules.IngressMutation{Classes: classes}}}}
				before := body.DeepCopy()
				err := ValidateRuleStatusBody(nil, []*rules.NamespaceRuleBodyNamespace{body})
				if tc.want == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.want)
				}
				require.Equal(t, before, body)
			})
		}
	}
}
