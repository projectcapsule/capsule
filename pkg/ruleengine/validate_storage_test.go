// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package ruleengine

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/projectcapsule/capsule/pkg/api/rules"
)

func TestValidateStorageRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		matches []rules.PersistentVolumeMatch
		want    string
	}{
		{name: "absent"},
		{name: "explicit all", matches: []rules.PersistentVolumeMatch{{Selector: &metav1.LabelSelector{}}}},
		{name: "missing selector", matches: []rules.PersistentVolumeMatch{{}}, want: "selector is required"},
		{name: "invalid name", matches: []rules.PersistentVolumeMatch{{Name: "UPPER", Selector: &metav1.LabelSelector{}}}, want: "name"},
		{name: "duplicate name", matches: []rules.PersistentVolumeMatch{{Name: "same", Selector: &metav1.LabelSelector{}}, {Name: "same", Selector: &metav1.LabelSelector{}}}, want: "duplicate"},
		{name: "invalid label", matches: []rules.PersistentVolumeMatch{{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "invalid!"}}}}, want: "selector"},
		{name: "invalid operator", matches: []rules.PersistentVolumeMatch{{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "pool", Operator: "Unknown"}}}}}, want: "selector"},
		{name: "template", matches: []rules.PersistentVolumeMatch{{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "{{ .tenant.metadata.name }}"}}}}},
		{name: "too many", matches: make([]rules.PersistentVolumeMatch, 65), want: "at most 64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStorageRules(0, rules.NamespaceRuleEnforceStorageBody{Volumes: tc.matches})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidateStorageClassRules(t *testing.T) {
	for _, family := range []string{"storage", "attributes", "snapshot"} {
		for _, tc := range []struct {
			name    string
			matches []rules.ClassMatch
			want    string
		}{
			{name: "name", matches: []rules.ClassMatch{{Exact: []string{"gold"}}}},
			{name: "selector", matches: []rules.ClassMatch{{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "customer"}}}}},
			{name: "explicit all", matches: []rules.ClassMatch{{Selector: &metav1.LabelSelector{}}}},
			{name: "empty", matches: []rules.ClassMatch{{}}, want: "at least one of"},
			{name: "negate without name", matches: []rules.ClassMatch{{Negate: true, Selector: &metav1.LabelSelector{}}}, want: "negate requires"},
			{name: "invalid expression", matches: []rules.ClassMatch{{Expression: "("}}, want: ".exp"},
			{name: "invalid selector", matches: []rules.ClassMatch{{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "!"}}}}, want: ".selector"},
			{name: "too many", matches: make([]rules.ClassMatch, 65), want: "at most 64"},
		} {
			t.Run(family+"/"+tc.name, func(t *testing.T) {
				c := rules.StorageClassEnforcement{}
				switch family {
				case "storage":
					c.Storage = tc.matches
				case "attributes":
					c.Attributes = tc.matches
				case "snapshot":
					c.Snapshot = tc.matches
				}
				err := validateStorageRules(0, rules.NamespaceRuleEnforceStorageBody{Classes: c})
				if tc.want == "" {
					if err != nil {
						t.Fatal(err)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error=%v, want %q", err, tc.want)
				}
			})
		}
	}
}
