// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

// Package ssa manages the server-side apply lifecycle of rendered resources.
package ssa

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/projectcapsule/capsule/pkg/api/meta"
	celruntime "github.com/projectcapsule/capsule/pkg/runtime/cel"
	clt "github.com/projectcapsule/capsule/pkg/runtime/client"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
)

// Metadata configures the labels used to track resources managed by a Manager.
type Metadata struct {
	CreatedByValue   string
	ManagedByValue   string
	ProtectedByValue string
	// ProtectionFieldOwnerPrefix scopes a shared protection marker to its controller family.
	// Empty retains conservative ownership checks.
	ProtectionFieldOwnerPrefix          string
	ProtectedByServiceAccount           string
	ProtectedByServiceAccountAnnotation string
	AppManagedByValue                   string
	LegacyCreatedLabel                  string
}

// Manager applies and prunes resources with server-side apply.
type Manager struct {
	Applied           ApplyCache
	Reader            client.Reader
	Mapper            k8smeta.RESTMapper
	Metadata          Metadata
	Conditions        celruntime.ResourceConditionCompiler
	ReplicationOwners ReplicationOwnerResolver
}

// ApplyOptions configures one server-side apply operation.
type ApplyOptions struct {
	Condition string

	FieldOwner        string
	Force             bool
	Adopt             bool
	Protect           bool
	DryRun            bool
	OwnerReference    *metav1.OwnerReference
	PreviouslyCreated bool
}

// ApplyResult describes the observed target, including partially completed writes.
type ApplyResult struct {
	// Generation is the generation returned by a successful content apply.
	Generation int64
	// ContentChanged compares the SSA response with its optimistic-lock base.
	ContentChanged bool
	ContentVersion string
	// UID identifies the target of LastApply, so retries cannot transfer it to a replacement.
	UID       types.UID
	LastApply *metav1.Time
	Created   bool
	Skipped   bool
	// PolicyReconciled means a skipped target is owned by this field manager
	// and its lifecycle metadata reflects the requested policy.
	PolicyReconciled bool
	// TargetObserved distinguishes a successful read (including NotFound) from a failed observation.
	TargetObserved bool
}

// PruneOptions configures one server-side apply prune operation.
type PruneOptions struct {
	FieldOwner        string
	PreviouslyCreated bool
	OwnerReference    *metav1.OwnerReference
}

// Apply creates a resource or acquires ownership of the desired fields on an
// existing resource. Existing resources must explicitly allow adoption.
func (m Manager) Apply(
	ctx context.Context,
	c client.Client,
	obj *unstructured.Unstructured,
	opts ApplyOptions,
) (ApplyResult, error) {
	desired, err := m.scopedObject(obj)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("resolving object scope: %w", err)
	}

	// Rendered input cannot assert lifecycle ownership. Creation provenance is
	// added below only after checking the live target; other tracking metadata
	// belongs to the lifecycle manager.
	meta.SetFilteredLabelsWithPrefixes(desired, map[string]struct{}{
		meta.CreatedByCapsuleLabel:      {},
		meta.NewManagedByCapsuleLabel:   {},
		meta.ProtectedByCapsuleLabel:    {},
		meta.ReplicationProtectionLabel: {},
	}, []string{meta.ProtectionLabelPrefix})

	protectionAnnotation := m.Metadata.ProtectedByServiceAccountAnnotation
	if protectionAnnotation != "" {
		annotations := desired.GetAnnotations()
		delete(annotations, protectionAnnotation)

		if opts.Protect && m.Metadata.ProtectedByServiceAccount != "" {
			if annotations == nil {
				annotations = map[string]string{}
			}

			annotations[protectionAnnotation] = m.Metadata.ProtectedByServiceAccount
		}

		desired.SetAnnotations(annotations)
	}

	if opts.Protect && m.Metadata.ProtectedByValue != "" {
		labels := desired.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}

		labels[meta.ProtectionLabelPrefix+m.Metadata.ProtectedByValue] = meta.ValueTrue
		desired.SetLabels(labels)
	}

	var snapshot []*unstructured.Unstructured

	if opts.Condition != "" {
		existing, result, err := m.checkCondition(ctx, c, desired, opts)
		if err != nil {
			return result, err
		}

		if result.Skipped {
			result.PolicyReconciled, err = m.reconcileSkippedPolicy(ctx, c, existing, opts)

			return result, err
		}

		snapshot = append(snapshot, existing)
	}

	snapshot, err = m.prepareProtection(ctx, c, desired, opts, snapshot)
	if err != nil {
		return ApplyResult{}, err
	}

	var targetUID types.UID
	if snapshot[0] != nil {
		targetUID = snapshot[0].GetUID()
	}

	_, created, err := m.managedMetadataPatches(ctx, c, desired, opts, snapshot...)
	if err != nil {
		return ApplyResult{TargetObserved: true, UID: targetUID, Created: created}, fmt.Errorf("evaluating managed metadata: %w", err)
	}

	cacheOptions := opts
	// Key verified provenance, rather than whether the caller has already
	// recorded a successful creation in its inventory.
	cacheOptions.PreviouslyCreated = created

	cacheKey, cacheable := m.applyCacheKey(c, desired, cacheOptions)
	if result, hit := m.cachedApply(cacheKey, cacheable, snapshot[0]); hit {
		return result, nil
	}

	if created {
		// Keep creation provenance across the content write too: status and
		// lifecycle decoration can both fail after a successful apply.
		labels := desired.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}

		labels[meta.CreatedByCapsuleLabel] = m.Metadata.CreatedByValue
		desired.SetLabels(labels)
	}

	var initialized *metav1.Time

	if snapshot[0] == nil {
		// Creation and its provenance must be atomic. SSA upsert alone cannot
		// distinguish creation from adoption or reject a concurrent creation.
		initialized, err = m.createTarget(ctx, c, desired, opts)

		targetUID = desired.GetUID()
		if err != nil {
			return ApplyResult{TargetObserved: true, UID: targetUID, Created: initialized != nil, LastApply: initialized}, err
		}

		if opts.DryRun {
			return ApplyResult{TargetObserved: true, UID: targetUID, Created: true}, nil
		}
	} else {
		existing := snapshot[0]
		if err := m.upgradeOwnership(ctx, c, existing, opts); err != nil {
			return ApplyResult{TargetObserved: true, UID: targetUID, Created: created}, err
		}

		desired.SetResourceVersion(existing.GetResourceVersion())
		desired.SetUID(existing.GetUID())
	}

	contentBaseVersion := desired.GetResourceVersion()
	// A conflict restarts reconciliation from fresh ownership and conditions.
	err = clt.PatchApply(ctx, c, desired, opts.FieldOwner, opts.Force, opts.DryRun)
	if err != nil {
		return ApplyResult{TargetObserved: true, UID: targetUID, Created: created, LastApply: initialized}, fmt.Errorf("applying object failed: %w", err)
	}

	// A server-side dry-run exercises discovery, authorization, admission,
	// schema validation, adoption, and SSA conflicts without persisting the
	// desired object. There is consequently no actual object or managed-fields
	// timestamp to read or decorate afterwards.
	if opts.DryRun {
		return ApplyResult{TargetObserved: true, UID: targetUID, Created: created}, nil
	}

	// Patch populates desired with the API response. A cached Get can still
	// return the pre-apply version and fail the metadata patch's precondition.
	actual := desired
	targetUID = actual.GetUID()
	lastApply := successfulApplyTime(actual, opts.FieldOwner)
	contentVersion := actual.GetResourceVersion()
	contentChanged := contentBaseVersion != contentVersion

	// Build patches against the resulting object: SSA can add protection
	// markers or relinquish legacy labels. Reuse the apply response.
	metadataOptions := opts
	metadataOptions.PreviouslyCreated = created

	patches, created, err := m.appliedMetadataPatches(ctx, c, desired, metadataOptions, actual)

	result := ApplyResult{TargetObserved: true, Generation: actual.GetGeneration(), ContentChanged: contentChanged, ContentVersion: contentVersion, UID: targetUID, LastApply: lastApply, Created: created}

	if err != nil {
		return result, err
	}

	if len(patches) > 0 {
		// Use optimistic locking rather than a JSON test: stale versions must
		// return 409 Conflict, not an indistinguishable 422 Invalid patch error.
		patches = append([]clt.JSONPatch{{Operation: clt.JSONPatchReplace, Path: "/metadata/resourceVersion", Value: actual.GetResourceVersion()}}, patches...)
	}

	log.FromContext(ctx).V(4).Info("applying managed resource metadata", "patches", len(patches))

	if err := clt.ApplyPatches(
		ctx,
		c,
		actual,
		patches,
		meta.ResourceControllerFieldOwnerPrefix(),
	); err != nil {
		return result, fmt.Errorf("applying managed metadata failed: %w", err)
	}

	m.recordApply(cacheKey, cacheable, actual, result)

	return result, nil
}

// Prune relinquishes the fields owned by FieldOwner. Resources known to have
// been created for the manager are deleted; adopted resources retain all
// fields owned by other managers.
func (m Manager) Prune(
	ctx context.Context,
	c client.Client,
	obj *unstructured.Unstructured,
	opts PruneOptions,
) (deleted bool, err error) {
	actual, err := m.scopedObjectReference(obj)
	if err != nil {
		return false, err
	}

	if actual.GetNamespace() != "" {
		reader := m.Reader
		if reader == nil {
			reader = c
		}

		ns := &corev1.Namespace{}
		if err := reader.Get(ctx, types.NamespacedName{Name: actual.GetNamespace()}, ns); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}

			return false, err
		}
	}

	if err := c.Get(ctx, client.ObjectKeyFromObject(actual), actual); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		return false, err
	}

	if !ownsTarget(actual, opts.FieldOwner, opts.OwnerReference) {
		return false, nil
	}

	owners, err := m.resourceFieldOwners(ctx, actual, opts.FieldOwner)
	if err != nil {
		return false, err
	}

	if m.isDeletable(actual, opts) && !hasOtherResourceOwners(owners, opts.FieldOwner) {
		uid, version := actual.GetUID(), actual.GetResourceVersion()

		err := c.Delete(ctx, actual, client.Preconditions{UID: &uid, ResourceVersion: &version})
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		return true, err
	}

	// Release lifecycle metadata while exact field ownership still authorizes
	// this manager. Then prune against the metadata patch's resulting version.
	if err := m.disown(ctx, c, actual, opts.FieldOwner, opts.OwnerReference, owners); err != nil {
		return false, err
	}

	// Applying only the resource identity causes SSA to remove every field
	// previously owned by this manager while preserving other managers' fields.
	prunePatch := objectReference(actual)
	prunePatch.SetResourceVersion(actual.GetResourceVersion())
	prunePatch.SetUID(actual.GetUID())

	if err := clt.PatchApply(ctx, c, prunePatch, opts.FieldOwner, false, false); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		return false, err
	}

	return false, nil
}

// Disown removes metadata which is not part of the caller's SSA field set.
// This retains rendered fields and requires live ownership of the target.
// Prune releases this metadata before relinquishing that ownership proof.
func (m Manager) Disown(
	ctx context.Context,
	c client.Client,
	obj *unstructured.Unstructured,
	fieldOwner string,
	ownerReference *metav1.OwnerReference,
) error {
	actual, err := m.scopedObjectReference(obj)
	if err != nil {
		return err
	}

	if err := c.Get(ctx, client.ObjectKeyFromObject(actual), actual); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}

		return err
	}

	if !ownsTarget(actual, fieldOwner, ownerReference) {
		return nil
	}

	return m.disown(ctx, c, actual, fieldOwner, ownerReference, nil)
}

// Orphan stops lifecycle management without removing the resource or
// relinquishing the fields applied by the previous manager. Capsule tracking
// metadata is removed only when no other Capsule resource field owner remains.
// Protection is removed only when no other owner of this controller remains.
// Departing field owners identify sibling origins releasing this same target
// together; they must not keep each other's lifecycle metadata alive.
func (m Manager) Orphan(
	ctx context.Context,
	c client.Client,
	obj *unstructured.Unstructured,
	fieldOwner string,
	ownerReference *metav1.OwnerReference,
	departing ...string,
) error {
	actual, err := m.scopedObjectReference(obj)
	if err != nil {
		return err
	}

	if err := c.Get(ctx, client.ObjectKeyFromObject(actual), actual); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}

		return err
	}

	if !ownsTarget(actual, fieldOwner, ownerReference) {
		return nil
	}

	owners, err := m.resourceFieldOwners(ctx, actual, fieldOwner)
	if err != nil {
		return err
	}

	for _, sibling := range departing {
		delete(owners, sibling)
	}

	patches := clt.RemoveOwnerReferencePatch(actual.GetOwnerReferences(), ownerReference)
	if !hasOtherResourceOwners(owners, fieldOwner) {
		patches = append(patches, m.orphanMetadataPatches(actual)...)
	}

	protection, err := m.protectionPatches(ctx, actual, false, fieldOwner, owners)
	if err != nil {
		return err
	}

	patches = append(patches, protection...)

	if len(patches) > 0 {
		// Ownership may have changed since the read. Reconcile again instead
		// of removing another manager's lifecycle metadata from stale state.
		patches = append([]clt.JSONPatch{{Operation: "test", Path: "/metadata/resourceVersion", Value: actual.GetResourceVersion()}}, patches...)
	}

	if err := clt.ApplyPatches(
		ctx,
		c,
		actual,
		patches,
		meta.ResourceControllerFieldOwnerPrefix(),
	); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}

		return err
	}

	return nil
}

// ResolveResourceID returns the canonical identity and scope of a resource as
// it will be managed. In particular, a namespace rendered onto a cluster-scoped
// resource is removed from the returned identity.
func (m Manager) ResolveResourceID(
	obj *unstructured.Unstructured,
	tenant string,
	origin string,
) (gvk.ResourceID, bool, error) {
	scoped, clusterScoped, err := m.scopedObjectWithScope(obj)
	if err != nil {
		return gvk.ResourceID{}, false, err
	}

	return gvk.NewResourceID(scoped, tenant, origin), clusterScoped, nil
}

// Combine lifecycle patches from the post-apply snapshot without another read.
func (m Manager) appliedMetadataPatches(ctx context.Context, c client.Client, desired *unstructured.Unstructured, opts ApplyOptions, actual *unstructured.Unstructured) ([]clt.JSONPatch, bool, error) {
	patches, created, err := m.managedMetadataPatches(ctx, c, desired, opts, actual)
	if err != nil {
		return nil, created, err
	}

	// A previous skipped apply may have assigned protection to the lifecycle
	// manager. Omitting it from this manager's SSA payload cannot remove it.
	protection, err := m.protectionPatches(ctx, actual, opts.Protect, opts.FieldOwner, nil)
	if err != nil {
		return nil, created, err
	}

	return append(patches, protection...), created, nil
}

func (m Manager) disown(ctx context.Context, c client.Client, actual *unstructured.Unstructured, fieldOwner string, ownerReference *metav1.OwnerReference, owners map[string]struct{}) error {
	if owners == nil {
		var err error

		owners, err = m.resourceFieldOwners(ctx, actual, fieldOwner)
		if err != nil {
			return err
		}
	}

	patches := clt.RemoveOwnerReferencePatch(actual.GetOwnerReferences(), ownerReference)
	// Legacy replication retention also releases admission protection. Leaving
	// created-by behind would look like an active parent with a stale index.
	if !hasOtherResourceOwners(owners, fieldOwner) {
		if m.Metadata.CreatedByValue == meta.ValueControllerReplications {
			patches = append(patches, m.orphanMetadataPatches(actual)...)
		} else if actual.GetLabels()[meta.NewManagedByCapsuleLabel] == m.Metadata.ManagedByValue {
			patches = append(patches, clt.PatchRemoveLabels(actual.GetLabels(), []string{meta.NewManagedByCapsuleLabel})...)
		}
	}
	// Protection is composed per controller, independently of shared tracking.
	// A skipped apply can leave it owned by the lifecycle manager after pruning.
	protection, err := m.protectionPatches(ctx, actual, false, fieldOwner, owners)
	if err != nil {
		return err
	}

	patches = append(patches, protection...)

	if len(patches) > 0 {
		// Another resource manager may have acquired the target since the read.
		patches = append([]clt.JSONPatch{{Operation: "test", Path: "/metadata/resourceVersion", Value: actual.GetResourceVersion()}}, patches...)
	}

	if err := clt.ApplyPatches(
		ctx,
		c,
		actual,
		patches,
		meta.ResourceControllerFieldOwnerPrefix(),
	); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}

		return err
	}

	return nil
}

func (m Manager) orphanMetadataPatches(actual *unstructured.Unstructured) (patches []clt.JSONPatch) {
	labels := actual.GetLabels()
	removeLabels := make([]string, 0, 5)

	if m.Metadata.CreatedByValue != "" {
		if value, ok := labels[meta.CreatedByCapsuleLabel]; ok && value == m.Metadata.CreatedByValue {
			removeLabels = append(removeLabels, meta.CreatedByCapsuleLabel)
		}
	}

	if m.Metadata.ManagedByValue != "" {
		if value, ok := labels[meta.NewManagedByCapsuleLabel]; ok && value == m.Metadata.ManagedByValue {
			removeLabels = append(removeLabels, meta.NewManagedByCapsuleLabel)
		}
	}

	if m.Metadata.AppManagedByValue != "" {
		if value, ok := labels[meta.AppManagedByLabel]; ok && value == m.Metadata.AppManagedByValue {
			removeLabels = append(removeLabels, meta.AppManagedByLabel)
		}
	}

	if m.Metadata.LegacyCreatedLabel != "" {
		if _, ok := labels[m.Metadata.LegacyCreatedLabel]; ok {
			removeLabels = append(removeLabels, m.Metadata.LegacyCreatedLabel)
		}
	}

	patches = append(patches, clt.PatchRemoveLabels(labels, removeLabels)...)

	return patches
}

func (m Manager) managedMetadataPatches(
	ctx context.Context,
	c client.Client,
	obj *unstructured.Unstructured,
	opts ApplyOptions,
	snapshot ...*unstructured.Unstructured,
) (patches []clt.JSONPatch, created bool, err error) {
	existing := obj.DeepCopy()

	switch {
	case len(snapshot) == 0:
		err = c.Get(ctx, client.ObjectKeyFromObject(existing), existing)
	case snapshot[0] == nil:
		err = apierrors.NewNotFound(schema.GroupResource{Resource: obj.GetKind()}, obj.GetName())
	default:
		existing = snapshot[0].DeepCopy()
	}

	switch {
	case apierrors.IsNotFound(err):
		created = true
	case err != nil:
		return nil, false, err
	default:
		created = opts.PreviouslyCreated && ownsTarget(existing, opts.FieldOwner, opts.OwnerReference)

		labels := existing.GetLabels()
		if value, ok := labels[meta.CreatedByCapsuleLabel]; ok && value == m.Metadata.CreatedByValue {
			created = true
		}

		if m.Metadata.LegacyCreatedLabel != "" {
			if _, ok := labels[m.Metadata.LegacyCreatedLabel]; ok {
				created = true

				patches = append(patches, clt.PatchRemoveLabels(labels, []string{
					m.Metadata.LegacyCreatedLabel,
				})...)
			}
		}
	}

	if !created && !opts.Adopt && !hasFieldManager(existing, opts.FieldOwner) {
		return nil, false, fmt.Errorf(
			"object %s/%s %s/%s exists and cannot be adopted",
			existing.GetAPIVersion(),
			existing.GetKind(),
			existing.GetNamespace(),
			existing.GetName(),
		)
	}

	if created {
		patches = append(
			patches,
			clt.AddOwnerReferencePatch(existing.GetOwnerReferences(), opts.OwnerReference)...,
		)

		if value, ok := existing.GetLabels()[meta.CreatedByCapsuleLabel]; !ok || value != m.Metadata.CreatedByValue {
			patches = append(patches, clt.AddLabelsPatch(existing.GetLabels(), map[string]string{
				meta.CreatedByCapsuleLabel: m.Metadata.CreatedByValue,
			})...)

			// Keep the local label view in sync so adding the managed-by label
			// does not try to create metadata.labels a second time.
			if existing.GetLabels() == nil {
				existing.SetLabels(map[string]string{
					meta.CreatedByCapsuleLabel: m.Metadata.CreatedByValue,
				})
			}
		}
	}

	if value, ok := existing.GetLabels()[meta.NewManagedByCapsuleLabel]; !ok || value != m.Metadata.ManagedByValue {
		patches = append(patches, clt.AddLabelsPatch(existing.GetLabels(), map[string]string{
			meta.NewManagedByCapsuleLabel: m.Metadata.ManagedByValue,
		})...)
	}

	return patches, created, nil
}

func (m Manager) scopedObjectReference(obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	scoped, err := m.scopedObject(obj)
	if err != nil {
		return nil, err
	}

	return objectReference(scoped), nil
}

func (m Manager) scopedObject(obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	scoped, _, err := m.scopedObjectWithScope(obj)

	return scoped, err
}

func (m Manager) scopedObjectWithScope(
	obj *unstructured.Unstructured,
) (*unstructured.Unstructured, bool, error) {
	scoped := obj.DeepCopy()
	if m.Mapper == nil {
		return scoped, false, nil
	}

	mapping, err := m.Mapper.RESTMapping(
		obj.GroupVersionKind().GroupKind(),
		obj.GroupVersionKind().Version,
	)
	if err != nil {
		return nil, false, err
	}

	clusterScoped := mapping.Scope.Name() == k8smeta.RESTScopeNameRoot
	if clusterScoped {
		scoped.SetNamespace("")
	}

	return scoped, clusterScoped, nil
}

func ownsTarget(actual *unstructured.Unstructured, fieldOwner string, ownerReference *metav1.OwnerReference) bool {
	return hasFieldManager(actual, fieldOwner) ||
		(ownerReference != nil && meta.HasLooseOwnerReference(actual, *ownerReference))
}

func (m Manager) isDeletable(actual *unstructured.Unstructured, opts PruneOptions) bool {
	if !ownsTarget(actual, opts.FieldOwner, opts.OwnerReference) {
		return false
	}

	if opts.PreviouslyCreated {
		return true
	}

	if value, ok := actual.GetLabels()[meta.CreatedByCapsuleLabel]; !ok || value != m.Metadata.CreatedByValue {
		return false
	}

	if opts.OwnerReference != nil && meta.HasLooseOwnerReference(actual, *opts.OwnerReference) {
		owners := meta.CapsuleFieldOwners(actual, meta.FieldManagerCapsulePrefix+"/resource/")
		for owner := range owners {
			if owner != opts.FieldOwner && owner != meta.ResourceControllerFieldOwnerPrefix() {
				return false
			}
		}

		return true
	}

	return meta.HasExactlyCapsuleOwners(
		actual,
		meta.FieldManagerCapsulePrefix+"/resource/",
		[]string{opts.FieldOwner, meta.ResourceControllerFieldOwnerPrefix()},
	)
}

func objectReference(obj *unstructured.Unstructured) *unstructured.Unstructured {
	actual := &unstructured.Unstructured{}
	actual.SetGroupVersionKind(obj.GroupVersionKind())
	actual.SetName(obj.GetName())
	actual.SetNamespace(obj.GetNamespace())

	return actual
}

func successfulApplyTime(obj *unstructured.Unstructured, manager string) *metav1.Time {
	lastApply := clt.LastApplyTimeForManager(obj, manager)
	if lastApply == nil && hasApplyManager(obj, manager) {
		// SSA can acquire shared fields without changing their values and omit
		// the manager's timestamp. Record the successful apply so cleanup does
		// not mistake this owned target for one that was never applied.
		return new(metav1.Now())
	}

	return lastApply
}

func hasApplyManager(obj *unstructured.Unstructured, manager string) bool {
	for _, fields := range obj.GetManagedFields() {
		if fields.Manager == manager && fields.Operation == metav1.ManagedFieldsOperationApply {
			return true
		}
	}

	return false
}
