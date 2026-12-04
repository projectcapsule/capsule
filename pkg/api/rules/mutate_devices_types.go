// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package rules

// DeviceMutation supplies DeviceClass defaults on claim and template creation.
// +kubebuilder:object:generate=true
type DeviceMutation struct {
	// Classes supplies defaults without replacing explicit class names.
	// +optional
	Classes DeviceClassMutation `json:"classes,omitzero"`
}

// DeviceClassMutation defaults every existing exactly request and firstAvailable alternative. Only merge is supported. Names support Tenant and Namespace templates.
// +kubebuilder:object:generate=true
type DeviceClassMutation struct {
	// Device fills an omitted, null or empty deviceClassName. The first applicable default wins.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Device string `json:"device,omitempty"`
}
