// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package events

const (
	ReasonForbiddenNetworkPolicyIngressCIDR = "ForbiddenNetworkPolicyIngressCIDR"
	ReasonForbiddenNetworkPolicyEgressCIDR  = "ForbiddenNetworkPolicyEgressCIDR"
	// Generic.
	ReasonTenantResourceWriteOp string = "TenantResourceWriteOp"
	ReasonOverprovision         string = "Overprovisioned"
	ReasonCordoning             string = "Cordoned"

	ReasonForcedNamespaceCleanup string = "ForcedNamespaceCleanup"

	// ForbiddenLabelReason used as reason string to deny forbidden labels.
	ReasonForbiddenLabel string = "ForbiddenLabel"
	// ForbiddenAnnotationReason used as reason string to deny forbidden annotations.
	ReasonForbiddenAnnotation string = "ForbiddenAnnotation"
	ReasonForbiddenMetadata   string = "ForbiddenMetadata"

	ReasonAdmissionFailure string = "AdmissionFailed"

	// RuleStatus.
	ReasonNamespaceRuleAudit        string = "NamespaceRuleAudit"
	ReasonForbiddenWorkloadType     string = "ForbiddenWorkloadType"
	ReasonForbiddenDisruptionBudget string = "ForbiddenDisruptionBudget"
	// Namespace.
	ReasonNamespaceHijack string = "ReasonNamespacePatch"

	// Tenant.
	ReasonTenantDefaulted     string = "TenantDefaulted"
	ReasonTenantAssigned      string = "TenantAssigned"
	ReasonInvalidTenantPrefix string = "InvalidTenantPrefix"
	ReasonPromotionDenied     string = "ReasonPromotionDenied"

	// Classes.
	ReasonMissingStorageClass    string = "MissingStorageClass"
	ReasonForbiddenStorageClass  string = "ForbiddenStorageClass"
	ReasonForbiddenPriorityClass string = "ForbiddenPriorityClass"
	ReasonMissingPriorityClass   string = "MissingPriorityClass"
	ReasonForbiddenRuntimeClass  string = "ForbiddenRuntimeClass"
	ReasonMissingRuntimeClass    string = "MissingRuntimeClass"
	ReasonForbiddenIngressClass  string = "ForbiddenIngressClass"
	ReasonMissingIngressClass    string = "MissingIngressClass"
	ReasonForbiddenGatewayClass  string = "ForbiddenGatewayClass"
	ReasonMissingGatewayClass    string = "MissingGatewayClass"
	ReasonMissingDeviceClass     string = "MissingDeviceClass"
	ReasonForbiddenDeviceClass   string = "ForbiddenDeviceClass"

	ReasonMissingVolumeSnapshotClass   string = "MissingVolumeSnapshotClass"
	ReasonForbiddenVolumeSnapshotClass string = "ForbiddenVolumeSnapshotClass"

	ReasonForbiddenVolumeAttributesClass string = "ForbiddenVolumeAttributesClass"

	// Nodes.
	ReasonForbiddenNodeSelectorUpdate string = "ForbiddenNodeSelectorUpdate"

	// Pods.
	ReasonMissingFQCI                string = "MissingFQCI"
	ReasonForbiddenContainerRegistry string = "ForbiddenContainerRegistry"
	ReasonForbiddenPullPolicy        string = "ForbiddenPullPolicy"
	ReasonForbiddenPodQoSClass       string = "ForbiddenQoSClass"
	ReasonForbiddenPodScheduler      string = "ForbiddenScheduler"
	ReasonForbiddenPodResources      string = "ForbiddenPodResources"
	ReasonForbiddenPodNodeSelector   string = "ForbiddenPodNodeSelector"
	ReasonForbiddenPodToleration     string = "ForbiddenPodToleration"
	ReasonForbiddenPodTopologySpread string = "ForbiddenPodTopologySpread"
	ReasonForbiddenPodAffinity       string = "ForbiddenPodAffinity"
	ReasonForbiddenSeccompProfile    string = "ForbiddenSeccompProfile"
	ReasonForbiddenAppArmorProfile   string = "ForbiddenAppArmorProfile"

	// Ingress.
	ReasonWildcardDenied           string = "WildcardDenied"
	ReasonIngressHostnameNotValid  string = "IngressHostnameNotValid"
	ReasonIngressHostnameEmpty     string = "IngressHostnameEmpty"
	ReasonIngressHostnameCollision string = "IngressHostnameCollision"
	ReasonForbiddenIngressHostname string = "ForbiddenIngressHostname"

	// Services.
	ReasonForbiddenExternalServiceIP string = "ForbiddenExternalServiceIP"
	ReasonForbiddenLoadBalancer      string = "ForbiddenLoadBalancer"
	ReasonForbiddenExternalName      string = "ForbiddenExternalName"
	ReasonForbiddenNodePort          string = "ForbiddenNodePort"
	ReasonForbiddenServiceType       string = "ForbiddenServiceType"
	ReasonForbiddenLoadBalancerCIDR  string = "ForbiddenLoadBalancerCIDR"

	// Storage.
	ReasonCrossTenantReference string = "CrossTenantReference"

	// ResourcePools.
	ReasonDisassociated string = "Disassociated"

	// CustomQuotas.
	ReasonUsageCalculationFailed = "UsageCalculationFailed"
	ReasonQuotaExceeded          = "QuotaExceeded"
)
