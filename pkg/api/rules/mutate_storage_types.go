// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package rules

// StorageMutation supplies class assignments on claim and dynamic snapshot creation.
// +kubebuilder:object:generate=true
type StorageMutation struct {
	// Classes assigns each storage class family independently.
	// +optional
	Classes StorageClassMutation `json:"classes,omitzero"`
}

// StorageClassMutation applies on CREATE only. Merge preserves every present value, including an explicit empty class; replace assigns the configured name. Names support Tenant and Namespace templates.
// +kubebuilder:object:generate=true
type StorageClassMutation struct {
	// Storage sets PVC storageClassName. Native defaults already present count as set. Use replace to override them.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Storage string `json:"storage,omitempty"`
	// Attributes sets PVC volumeAttributesClassName. Class existence is left to Kubernetes.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Attributes string `json:"attributes,omitempty"`
	// Snapshot sets volumeSnapshotClassName on new dynamic snapshots. Pre-provisioned and group snapshots retain native behavior.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Snapshot string `json:"snapshot,omitempty"`
}
