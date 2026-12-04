// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// NamespaceRuleEnforceStorageBody controls volume access and class references.
// +kubebuilder:object:generate=true
type NamespaceRuleEnforceStorageBody struct {
	// Volumes matches additional unlabeled PVs. Tenant ownership remains an independent boundary.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Volumes []PersistentVolumeMatch `json:"volumes,omitempty"`
	// Classes restricts each storage class family independently.
	// +optional
	Classes StorageClassEnforcement `json:"classes,omitzero"`
}

// StorageClassEnforcement contains independent policies for claims and snapshots.
// +kubebuilder:object:generate=true
type StorageClassEnforcement struct {
	// Storage matches PVC storageClassName, including embedded claim templates. Explicit empty names opt out of provisioning. Enforcing rules reject unresolved omitted names so later defaulting cannot bypass request audiences.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Storage []ClassMatch `json:"storage,omitempty"`
	// Attributes matches PVC volumeAttributesClassName, including claim templates. Unset and empty names are not matched. Restoring the applied class cancels a modification.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Attributes []ClassMatch `json:"attributes,omitempty"`
	// Snapshot matches VolumeSnapshot volumeSnapshotClassName. Pre-provisioned snapshots retain native behavior; dynamic snapshots must settle their class when enforcement cannot safely defer to the snapshot-controller.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Snapshot []ClassMatch `json:"snapshot,omitempty"`
}

// PersistentVolumeMatch matches labels on the referenced PersistentVolume.
// +kubebuilder:object:generate=true
type PersistentVolumeMatch struct {
	// Name identifies this match in admission and audit messages.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name,omitempty"`
	// Selector matches existing PV labels. An explicit {} matches all PVs.
	// Capsule tenant ownership cannot be overridden by a selector or allow decision.
	// +kubebuilder:validation:Required
	Selector *metav1.LabelSelector `json:"selector"`
}
