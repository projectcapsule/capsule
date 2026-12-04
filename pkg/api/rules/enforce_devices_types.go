// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package rules

// NamespaceRuleEnforceDevicesBody controls DRA references without granting administrative device access.
// +kubebuilder:object:generate=true
type NamespaceRuleEnforceDevicesBody struct {
	// Classes restricts device references independently of legacy Tenant restrictions.
	// +optional
	Classes DeviceClassEnforcement `json:"classes,omitzero"`
}

// DeviceClassEnforcement contains the policies for DRA claims and templates.
// +kubebuilder:object:generate=true
type DeviceClassEnforcement struct {
	// Device matches every requested DeviceClass, including firstAvailable alternatives.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Device []ClassMatch `json:"device,omitempty"`
}
