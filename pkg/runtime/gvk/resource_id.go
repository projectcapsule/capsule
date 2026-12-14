// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package gvk

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"unicode/utf8"

	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type TenantResourceID struct {
	Tenant string `json:"tenant,omitempty"`
}

type TenantResourceIDWithOrigin struct {
	TenantResourceID `json:",inline"`

	Origin string `json:"origin,omitempty"`
}

// ResourceID represents the decomposed parts of a Kubernetes resource identity.
type ResourceID struct {
	TenantResourceIDWithOrigin `json:",inline"`

	Group     string `json:"group,omitempty"`
	Version   string `json:"version,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
	Namespace string `json:"namespace,omitempty"`
}

// ResourceKey builds the canonical key string used for maps/sets.
// Non-namespaced objects will have "_" as the namespace component.
func NewResourceID(u *unstructured.Unstructured, tenant string, origin string) ResourceID {
	gvk := u.GroupVersionKind()

	return ResourceID{
		Group:     gvk.Group,
		Version:   gvk.Version,
		Kind:      gvk.Kind,
		Name:      u.GetName(),
		Namespace: u.GetNamespace(),
		Tenant:    tenant,
		Origin:    origin,
	}
}

func (r ResourceID) GetName() string {
	return r.Name
}

func (r ResourceID) GetNamespace() string {
	return r.Namespace
}

// GVK returns the schema.GroupVersionKind of the resource.
func (r ResourceID) GetGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   r.Group,
		Version: r.Version,
		Kind:    r.Kind,
	}
}

func (r ResourceID) GetGVKKey(sep string) string {
	if sep == "" {
		sep = "\x1f"
	}

	return fmt.Sprintf("%s%s%s%s%s%s%s%s%s%s",
		r.Group, sep,
		r.Version, sep,
		r.Kind, sep,
		r.Namespace, sep,
		r.Name, sep,
	)
}

func (r ResourceID) GetKey(sep string) string {
	// Use a delimiter that won’t appear in fields normally; '\x1f' (unit separator) is great.
	if sep == "" {
		sep = "\x1f"
	}

	return fmt.Sprintf("%s%s%s%s%s%s%s%s%s%s%s%s%s%s",
		r.Group, sep,
		r.Version, sep,
		r.Kind, sep,
		r.Namespace, sep,
		r.Name, sep,
		r.Tenant, sep,
		r.Origin, sep,
	)
}

func (r ResourceID) FieldOwner(sep string) string {
	// Use a delimiter that won’t appear in fields normally; '\x1f' (unit separator) is great.
	if sep == "" {
		sep = "/"
	}

	return fmt.Sprintf("%s%s%s%s%s%s",
		r.Namespace, sep,
		r.Tenant, sep,
		r.Origin, sep,
	)
}

// FieldManager constructs the complete replication SSA manager. Valid legacy
// names are unchanged; oversized paths retain the parent lookup prefix and a
// readable prefix, followed by a checksum of the complete untruncated name.
func (r ResourceID) FieldManager(prefix string) string {
	manager := prefix + "/" + r.FieldOwner("")
	if len(manager) <= metav1validation.FieldManagerMaxLength {
		return manager
	}

	sum := sha256.Sum256([]byte(manager))
	checksum := hex.EncodeToString(sum[:16])
	// Keep the checksum in its own path segment and retain the trailing slash,
	// preserving the ownership lookup format even when the tenant is truncated.
	end := metav1validation.FieldManagerMaxLength - len(checksum) - 2
	for end > 0 && !utf8.RuneStart(manager[end]) {
		end--
	}

	return manager[:end] + "/" + checksum + "/"
}

// PhysicalResourceKey identifies a Kubernetes object independently of its served
// API version by resolving GroupResource and scope through mapper when available.
func PhysicalResourceKey(mapper k8smeta.RESTMapper, ref ResourceID, clusterScoped bool) string {
	objGVK := ref.GetGVK()
	targetGroup := objGVK.Group
	targetResource := objGVK.Kind

	if mapper != nil && objGVK.Kind != "" {
		if mapping, err := mapper.RESTMapping(objGVK.GroupKind(), objGVK.Version); err == nil && mapping != nil {
			targetGroup = mapping.Resource.Group
			targetResource = mapping.Resource.Resource

			if mapping.Scope.Name() == k8smeta.RESTScopeNameRoot {
				clusterScoped = true
			}
		}
	}

	ns := ref.GetNamespace()
	if clusterScoped {
		ns = ""
	}

	return targetGroup + "\x1f" + targetResource + "\x1f" + ns + "\x1f" + ref.GetName()
}
