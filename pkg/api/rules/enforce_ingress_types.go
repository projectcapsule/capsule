// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import "github.com/projectcapsule/capsule/pkg/api/runtime"

// +kubebuilder:validation:Enum=Ingress;Route;ListenerSet;HTTPRoute;Gateway;TLSRoute;GRPCRoute
type IngressType string

const (
	IngressTypeIngress     IngressType = "Ingress"
	IngressTypeRoute       IngressType = "Route"
	IngressTypeListenerSet IngressType = "ListenerSet"
	IngressTypeHTTPRoute   IngressType = "HTTPRoute"
	IngressTypeGateway     IngressType = "Gateway"
	IngressTypeTLSRoute    IngressType = "TLSRoute"
	IngressTypeGRPCRoute   IngressType = "GRPCRoute"
)

// NamespaceRuleEnforceIngressBody defines hostname and class enforcement for Kubernetes
// Ingress and Gateway API resources.
//
// +kubebuilder:object:generate=true
type NamespaceRuleEnforceIngressBody struct {
	// Types defines the resource kinds to which hostname enforcement applies.
	// Gateway targets gateway.networking.k8s.io/v1. Served v1beta1 Gateway
	// requests receive the same rules to prevent bypass through another version.
	//
	// +kubebuilder:validation:MinItems=1
	Types []IngressType `json:"types,omitempty"`

	// Hostnames defines allowed, denied, or audited hostname expressions.
	// A resource targeted by an allow or deny rule must declare non-empty values
	// in all hostname fields. Audit-only rules record missing hostnames without
	// denying them.
	//
	// +kubebuilder:validation:MinItems=1
	Hostnames []runtime.ExpressionMatch `json:"hostnames,omitempty"`

	// Classes restricts IngressClass and GatewayClass independently of Types.
	// +optional
	Classes IngressClassEnforcement `json:"classes,omitzero"`
}

// IngressClassEnforcement contains independent ingress and gateway class policies.
// +kubebuilder:object:generate=true
type IngressClassEnforcement struct {
	// Ingress matches IngressClass references, including the legacy annotation.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Ingress []ClassMatch `json:"ingress,omitempty"`
	// Gateway matches GatewayClass references.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Gateway []ClassMatch `json:"gateway,omitempty"`
}

func (c IngressClassEnforcement) ForType(kind IngressType) []ClassMatch {
	// Only these resources carry class references.
	//exhaustive:ignore
	switch kind {
	case IngressTypeIngress:
		return c.Ingress
	case IngressTypeGateway:
		return c.Gateway
	default:
		return nil
	}
}
