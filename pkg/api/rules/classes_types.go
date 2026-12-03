// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ClassMatch matches a referenced class by name or by the class object's labels.
// Entries and their name/selector criteria are ORed. At least one criterion is
// required. An omitted selector has no label criterion; an explicit {} selects
// every existing class. Native resource-specific reference semantics still apply.
// +kubebuilder:object:generate=true
type ClassMatch struct {
	// Exact matches one of the provided class names.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	Exact []string `json:"exact,omitempty"`
	// Exp matches the class name by regular expression.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Expression string `json:"exp,omitempty"`
	// Negate inverts the combined exact/exp name match, independently of Selector.
	// It requires at least one name criterion.
	// +optional
	Negate bool `json:"negate,omitempty"`
	// Selector matches labels on the referenced class, not on its consumer.
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}
