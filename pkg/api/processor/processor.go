// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"context"

	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule/pkg/api/meta"
	celruntime "github.com/projectcapsule/capsule/pkg/runtime/cel"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
	"github.com/projectcapsule/capsule/pkg/runtime/ssa"
)

type Processor struct {
	Applied                      ssa.ApplyCache
	ReplicationOwners            ssa.ReplicationOwnerResolver
	Conditions                   celruntime.ResourceConditionCompiler
	Configuration                configuration.Configuration
	AllowCrossNamespaceSelection bool
	GatherClient                 client.Reader
	Mapper                       k8smeta.RESTMapper
}

type ProcessorOptions struct {
	// Sources protects inputs from writes and relinquishes lifecycle management
	// without pruning their data.
	Sources *SourceObjects
	// TrackHealth captures target identity only for opt-in replication health checks.
	TrackHealth      bool
	FieldOwnerPrefix string
	Prune            bool
	Adopt            bool
	Force            bool
	Owner            *metav1.OwnerReference
	// PublishStatus persists intermediate inventory bridges before mutating live field managers.
	PublishStatus func(ctx context.Context, items meta.ProcessedItems) error
	// ReadStatus loads the latest persisted inventory from the uncached API reader during conflict retries.
	ReadStatus func(ctx context.Context) (meta.ProcessedItems, error)
}

// Scope narrows a reconciliation down to the items replicated into a
// single Namespace of a single Tenant.
type Scope struct {
	Tenant    string
	Namespace string
}

// Matches states whether the given resource identity belongs to the scope.
func (s Scope) Matches(id gvk.ResourceID) bool {
	return id.Tenant == s.Tenant && id.Namespace == s.Namespace
}
