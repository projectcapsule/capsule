// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package processor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/projectcapsule/capsule/pkg/api/meta"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	clt "github.com/projectcapsule/capsule/pkg/runtime/client"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
	"github.com/projectcapsule/capsule/pkg/runtime/ssa"
)

func (p *Processor) Reconcile(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	processed *meta.ProcessedItems,
	acc Accumulator,
	opts ProcessorOptions,
) (err error) {
	if err := opts.Sources.ValidateTargets(acc); err != nil {
		return err
	}

	log.V(5).Info("starting pruning items", "present", len(*processed))

	if itemErrors := p.migrateGeneratorOrigins(ctx, c, processed, acc, opts); itemErrors > 0 {
		return fmt.Errorf("migrating of %d resources failed", itemErrors)
	}

	if itemErrors := p.pruneProcessedItems(ctx, log, c, processed, acc, opts); itemErrors > 0 {
		return fmt.Errorf("pruning of %d resources failed", itemErrors)
	}

	log.V(5).Info("accumulation after pruning", "items", len(acc))

	if itemErrors := p.applyAccumulatedItems(ctx, log, c, processed, acc, opts); itemErrors > 0 {
		return fmt.Errorf("applying of %d resources failed", itemErrors)
	}

	log.V(4).Info("processing completed")

	return nil
}

// ReconcileNamespace applies the accumulated items targeting a single Namespace of a
// single Tenant, returning the processed items of that scope only.
//
// Contrarily to Reconcile, the given Accumulator is not authoritative for the whole
// Tenant: nothing is pruned, nor disowned, since the items missing from it may just
// belong to a Namespace this run knows nothing about. Pruning remains a duty of the
// full reconciliation.
//
// The returned items are meant to be grafted on the persisted status through
// meta.ProcessedItems.ReplaceScope, which leaves the other Namespaces untouched.
// They are returned along an error too, since they carry the outcome of the single
// items which have been processed.
func (p *Processor) ReconcileNamespace(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	current meta.ProcessedItems,
	acc Accumulator,
	opts ProcessorOptions,
	scope Scope,
) (meta.ProcessedItems, error) {
	if scope.Namespace == "" {
		return nil, fmt.Errorf("cannot process a Namespace scope without a Namespace")
	}

	log = log.WithValues("tenant", scope.Tenant, "namespace", scope.Namespace)

	processed := current.InScope(scope.Tenant, scope.Namespace)

	scoped, skipped := scopedAccumulator(acc, scope)
	if skipped > 0 {
		log.V(5).Info("ignored accumulated items out of the processed scope", "ignored", skipped)
	}

	log.V(5).Info("starting scoped processing", "present", len(processed), "items", len(scoped))

	if err := opts.Sources.ValidateTargets(scoped); err != nil {
		return processed, err
	}

	if itemErrors := p.migrateGeneratorOrigins(ctx, c, &processed, scoped, opts); itemErrors > 0 {
		return processed, fmt.Errorf("migrating of %d resources failed", itemErrors)
	}

	if itemErrors := p.applyAccumulatedItems(ctx, log, c, &processed, scoped, opts); itemErrors > 0 {
		return processed, fmt.Errorf("applying of %d resources failed", itemErrors)
	}

	log.V(4).Info("scoped processing completed")

	return processed, nil
}

// Retains the accumulated items belonging to the given scope only, along with the
// amount of the ignored ones.
func scopedAccumulator(acc Accumulator, scope Scope) (Accumulator, int) {
	scoped := make(Accumulator, len(acc))
	ignored := 0

	for key, item := range acc {
		if item == nil {
			continue
		}

		if !scope.Matches(item.Resource) {
			ignored++

			continue
		}

		scoped[key] = item
	}

	return scoped, ignored
}

func (p *Processor) pruneProcessedItems(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	processed *meta.ProcessedItems,
	acc Accumulator,
	opts ProcessorOptions,
) int {
	type pendingPrune struct {
		item meta.ObjectReferenceStatus
		obj  *unstructured.Unstructured
	}

	var (
		pending   []pendingPrune
		departing map[gvk.ResourceKey][]string
	)

	itemErrors := 0

	for index, item := range *processed {
		if _, exists := acc[item.GetKey("")]; exists {
			continue
		}

		if item.LastApply.IsZero() {
			pending = append(pending, pendingPrune{item: item})

			continue
		}

		obj, err := p.objectForProcessedItem(item)
		if failAndRecord(processed, &itemErrors, item, "resolving resource scope failed: ", err) {
			continue
		}

		if opts.Sources.Contains(obj) {
			// Persist safe cleanup intent even if release fails and the next
			// reconcile runs after deletion, when sources are no longer gathered.
			item.Policy = item.Policy.DeepCopy()
			if item.Policy == nil {
				item.Policy = &apiruntime.ResourceTemplatePolicy{}
			}

			item.Policy.Deletion = apiruntime.ResourceDeletionPolicyOrphan
			(*processed)[index].Policy = item.Policy
		}

		if item.Policy != nil && item.Policy.ShouldOrphan() {
			if departing == nil {
				departing = make(map[gvk.ResourceKey][]string)
			}

			key, _ := gvk.KeyFromUnstructured(obj)
			key.Version = ""
			departing[key] = append(departing[key], opts.FieldOwnerPrefix+"/"+item.FieldOwner(""))
		}

		pending = append(pending, pendingPrune{item: item, obj: obj})
	}

	for _, candidate := range pending {
		item, obj := candidate.item, candidate.obj
		if item.LastApply.IsZero() {
			processed.RemoveItem(item)

			continue
		}

		key, _ := gvk.KeyFromUnstructured(obj)
		key.Version = ""

		if p.pruneProcessedItem(ctx, log, c, processed, opts, item, obj, departing[key], &itemErrors) {
			continue
		}

		p.disownProcessedItem(ctx, c, processed, opts, item, obj, &itemErrors)
	}

	return itemErrors
}

func (p *Processor) pruneProcessedItem(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	processed *meta.ProcessedItems,
	opts ProcessorOptions,
	item meta.ObjectReferenceStatus,
	obj *unstructured.Unstructured,
	departing []string,
	itemErrors *int,
) bool {
	if item.Policy != nil && item.Policy.ShouldOrphan() {
		fieldOwner := opts.FieldOwnerPrefix + "/" + item.FieldOwner("")

		err := p.resourceManager().Orphan(ctx, c, obj, fieldOwner, opts.Owner, departing...)
		if !failAndRecord(processed, itemErrors, item, "orphaning failed for item: ", err) {
			processed.RemoveItem(item)
		}

		return true
	}

	if item.Policy == nil && !opts.Prune {
		return false
	}

	log.V(4).Info("pruning resources", "Kind", item.Kind, "Name", item.Name, "Namespace", item.Namespace)

	fieldOwner := opts.FieldOwnerPrefix + "/" + item.FieldOwner("")

	_, err := p.Prune(ctx, c, obj, fieldOwner, &item, opts.Owner)
	if failAndRecord(processed, itemErrors, item, "pruning failed for item: ", err) {
		return true
	}

	processed.RemoveItem(item)

	return true
}

func (p *Processor) disownProcessedItem(
	ctx context.Context,
	c client.Client,
	processed *meta.ProcessedItems,
	opts ProcessorOptions,
	item meta.ObjectReferenceStatus,
	obj *unstructured.Unstructured,
	itemErrors *int,
) {
	fieldOwner := opts.FieldOwnerPrefix + "/" + item.FieldOwner("")

	err := p.resourceManager().Disown(ctx, c, obj, fieldOwner, opts.Owner)
	if err != nil {
		if apierrors.IsNotFound(err) {
			processed.RemoveItem(item)

			return
		}

		if failAndRecord(processed, itemErrors, item, "disowning failed for item: ", err) {
			return
		}
	}

	processed.RemoveItem(item)
}

func (p *Processor) applyAccumulatedItems(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	processed *meta.ProcessedItems,
	acc Accumulator,
	opts ProcessorOptions,
) int {
	itemErrors := 0
	terminatingNamespaces := map[string]bool{}

	var healthTargets appliedHealthTargets

	if opts.TrackHealth {
		healthTargets = make(appliedHealthTargets, len(acc))
	}

	for _, item := range acc {
		if p.applyAccumulatedItem(ctx, log, c, processed, item, opts, terminatingNamespaces, healthTargets) {
			itemErrors++
		}
	}

	if opts.TrackHealth {
		healthTargets.finalize(*processed)
	}

	return itemErrors
}

func (p *Processor) applyAccumulatedItem(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	processed *meta.ProcessedItems,
	item *AccumulatorItem,
	opts ProcessorOptions,
	terminatingNamespaces map[string]bool,
	healthTargets appliedHealthTargets,
) bool {
	or := meta.ObjectReferenceStatus{
		ResourceID: item.Resource,
		Type:       meta.ReadyCondition,
	}
	if current := processed.GetItem(item.Resource); current != nil {
		or = *current
	}

	clusterScoped, err := p.isClusterScoped(item.Resource.GetGVK())
	if err != nil {
		or.Status = metav1.ConditionFalse
		or.Message = "resolving resource scope failed: " + err.Error()
		processed.UpdateItem(or)

		return true
	}

	or.ClusterScoped = clusterScoped
	hadError := false
	healthApplied := false

	for _, obj := range *item.Objects {
		if p.applyAccumulatorObject(ctx, log, c, processed, item, obj, opts, terminatingNamespaces, &or, &healthApplied, healthTargets) {
			hadError = true
		}
	}

	if opts.TrackHealth && !healthApplied && !hadError {
		if current := processed.GetItem(item.Resource); current != nil {
			current.Health = nil
		}
	}

	return hadError
}

func (p *Processor) applyAccumulatorObject(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	processed *meta.ProcessedItems,
	item *AccumulatorItem,
	obj AccumulatorObject,
	opts ProcessorOptions,
	terminatingNamespaces map[string]bool,
	or *meta.ObjectReferenceStatus,
	healthApplied *bool,
	healthTargets appliedHealthTargets,
) bool {
	fieldOwner := opts.FieldOwnerPrefix + "/" + item.Resource.FieldOwner("")

	terminating, namespace, err := p.isNamespaceTerminatingForObject(ctx, obj.Object, terminatingNamespaces)
	if err != nil {
		or.Status = metav1.ConditionFalse
		or.Message = "checking namespace termination failed for item " + obj.Origin.Origin + ": " + err.Error()

		processed.UpdateItem(*or)

		return true
	}

	if terminating {
		log.V(4).Info(
			"skipping apply because namespace is terminating",
			"item", obj.Origin.Origin,
			"namespace", namespace,
			"Kind", obj.Object.GetKind(),
			"Name", obj.Object.GetName(),
		)

		processed.RemoveItem(*or)

		return false
	}

	result, err := p.Apply(
		ctx,
		c,
		obj.Object,
		fieldOwner,
		opts.Force,
		opts.Adopt,
		opts.Owner,
		or,
		obj.Policy,
	)
	if opts.TrackHealth && result.ContentVersion != "" && !result.Skipped {
		or.Health = healthTargets.record(item.Resource, result, or.Health)
		*healthApplied = err == nil
	} else if !opts.TrackHealth {
		or.Health = nil
	}

	or.Created = or.Created || result.Created

	switch {
	case err != nil:
		if result.LastApply != nil {
			// A first successful content write needs its cleanup policy even
			// when metadata fails. Previously applied items, including legacy
			// items with nil Policy, must retain their effective policy.
			if !result.Skipped && or.LastApply.IsZero() && or.Policy == nil {
				or.Policy = processedPolicy(obj.Policy)
			}

			or.LastApply = *result.LastApply
		}

		or.Status = metav1.ConditionFalse
		or.Message = "apply failed for item " + obj.Origin.Origin + ": " + err.Error()

		log.V(4).Info("failed to apply item", "item", obj.Origin.Origin)
	case result.Skipped:
		or.Status = metav1.ConditionTrue
		or.Message = ssa.ConditionNotMet

		or.Created = result.Created

		if or.LastApply.IsZero() && result.LastApply != nil {
			or.LastApply = *result.LastApply
		}

		if result.PolicyReconciled {
			or.Policy = processedPolicy(obj.Policy)
		}
	default:
		or.Created = result.Created
		or.Policy = processedPolicy(obj.Policy)

		if result.LastApply != nil {
			or.LastApply = *result.LastApply
		}

		or.Status = metav1.ConditionTrue
		or.Message = ""

		log.V(4).Info("successfully applied item", "item", obj.Origin.Origin, "version", or.LastApply)
	}

	processed.UpdateItem(*or)

	return err != nil
}

// Conditions are evaluated from the source block, never from item status.
// Keep a detached lifecycle snapshot without duplicating CEL text per target.
func processedPolicy(policy *apiruntime.ResourceReplicationPolicy) *apiruntime.ResourceTemplatePolicy {
	if policy == nil {
		return nil
	}

	return policy.ResourceTemplatePolicy.DeepCopy()
}

func (p *Processor) objectForProcessedItem(item meta.ObjectReferenceStatus) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(item.GetGVK())
	obj.SetName(item.GetName())

	clusterScoped := item.ClusterScoped
	if !clusterScoped {
		var err error

		clusterScoped, err = p.isClusterScoped(item.GetGVK())
		if err != nil {
			return nil, err
		}
	}

	ns := item.GetNamespace()
	if ns != "" && !clusterScoped {
		obj.SetNamespace(ns)
	}

	return obj, nil
}

func failAndRecord(
	processed *meta.ProcessedItems,
	itemErrors *int,
	item meta.ObjectReferenceStatus,
	msg string,
	err error,
) bool {
	if err == nil {
		return false
	}

	(*itemErrors)++
	item.Status = metav1.ConditionFalse
	item.Message = msg + err.Error()
	item.Policy = item.Policy.DeepCopy()
	processed.UpdateItem(item)

	return true
}

// Prune relinquishes the fields owned by fieldOwner and deletes resources
// which were created exclusively for this processor item.
func (p *Processor) Prune(
	ctx context.Context,
	c client.Client,
	obj *unstructured.Unstructured,
	fieldOwner string,
	current *meta.ObjectReferenceStatus,
	owner *metav1.OwnerReference,
) (deleted bool, err error) {
	created := current != nil && current.Created

	return p.resourceManager().Prune(ctx, c, obj, ssa.PruneOptions{
		FieldOwner:        fieldOwner,
		PreviouslyCreated: created,
		OwnerReference:    owner,
	})
}

func (p *Processor) resourceManager() ssa.Manager {
	return ssa.Manager{
		Applied:           p.Applied,
		ReplicationOwners: p.ReplicationOwners,
		Conditions:        p.Conditions,
		Reader:            p.GatherClient,
		Mapper:            p.Mapper,
		Metadata: ssa.Metadata{
			CreatedByValue:     meta.ValueControllerReplications,
			ManagedByValue:     meta.ValueControllerReplications,
			ProtectedByValue:   meta.ValueControllerReplications,
			LegacyCreatedLabel: meta.ResourcesLabel,
		},
	}
}

func (r *Processor) isClusterScoped(gvk schema.GroupVersionKind) (bool, error) {
	mapping, err := r.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, err
	}

	return mapping.Scope.Name() == k8smeta.RESTScopeNameRoot, nil
}

func (r *Processor) Apply(
	ctx context.Context,
	c client.Client,
	obj *unstructured.Unstructured,
	fieldOwner string,
	force bool,
	adopt bool,
	ownerreference *metav1.OwnerReference,
	current *meta.ObjectReferenceStatus,
	policy *apiruntime.ResourceReplicationPolicy,
) (ssa.ApplyResult, error) {
	previouslyCreated := current != nil && current.Created

	options := ssa.ApplyOptions{
		FieldOwner:        fieldOwner,
		Force:             force,
		Adopt:             adopt,
		OwnerReference:    ownerreference,
		PreviouslyCreated: previouslyCreated,
	}

	if policy != nil {
		options.Condition = policy.Condition
		options.Force = policy.Force
		options.Adopt = policy.AllowsAdoption()
		options.Protect = policy.IsProtected()
	}

	manager := r.resourceManager()

	result, err := manager.Apply(ctx, c, obj, options)
	if !retryableApplyConflict(err) {
		return result, err
	}

	return retryApply(ctx, manager, c, obj, options, result, err)
}

func retryableApplyConflict(err error) bool {
	// AlreadyExists means another reconcile created the target after our read.
	// Retrying re-reads it, so Capsule-owned targets take the update path and
	// foreign ones still hit the adoption check.
	if apierrors.IsAlreadyExists(err) {
		return true
	}

	return apierrors.IsConflict(err) && !apierrors.HasStatusCause(err, metav1.CauseTypeFieldManagerConflict)
}

func retryApply(ctx context.Context, manager ssa.Manager, c client.Client, obj *unstructured.Unstructured, options ssa.ApplyOptions, result ssa.ApplyResult, applyErr error) (ssa.ApplyResult, error) {
	first := true

	// Native controllers can update a new target's status between creation and
	// SSA. Retry the whole target operation, including its condition and ownership
	// reads, rather than replaying a patch with the same resource version.
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		if first {
			// Count the completed first attempt against the retry budget and
			// wait before reading the target again. Keep this off the fast path.
			first = false

			return false, nil
		}

		previous := result

		result, applyErr = manager.Apply(ctx, c, obj, options)
		if !result.TargetObserved {
			// A failed read says nothing about the last confirmed write. Keep it
			// tracked for cleanup; absence and replacement are observations instead.
			result.UID, result.LastApply, result.Created = previous.UID, previous.LastApply, previous.Created
		} else if result.LastApply == nil && result.UID != "" && result.UID == previous.UID {
			// A successful create or content write still needs cleanup if later
			// attempts fail. Never carry that timestamp onto a replacement target.
			result.LastApply = previous.LastApply
		}

		if result.UID != "" && result.UID == previous.UID {
			result.ContentChanged = result.ContentChanged || previous.ContentChanged
			if result.ContentVersion == "" {
				result.ContentVersion = previous.ContentVersion
				result.Generation = previous.Generation
			}
		}

		if retryableApplyConflict(applyErr) {
			return false, nil
		}

		return applyErr == nil, applyErr
	})
	if wait.Interrupted(err) && ctx.Err() == nil && applyErr != nil {
		return result, applyErr
	}

	return result, err
}

func (r *Processor) isNamespaceTerminatingForObject(
	ctx context.Context,
	obj *unstructured.Unstructured,
	cache map[string]bool,
) (terminating bool, namespace string, err error) {
	// The Namespace object itself is cluster-scoped, but if Capsule is applying
	// a Namespace which is already terminating, we should skip it as well.
	if obj.GroupVersionKind().Group == "" && obj.GetKind() == "Namespace" {
		namespace = obj.GetName()

		ns := &corev1.Namespace{}
		if err := r.GatherClient.Get(ctx, types.NamespacedName{Name: namespace}, ns); err != nil {
			if apierrors.IsNotFound(err) {
				cache[namespace] = false

				return false, namespace, nil
			}

			return false, namespace, err
		}

		terminating = ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating

		cache[namespace] = terminating

		return terminating, namespace, nil
	}

	mapping, err := r.Mapper.RESTMapping(
		obj.GroupVersionKind().GroupKind(),
		obj.GroupVersionKind().Version,
	)
	if err != nil {
		return false, "", err
	}

	if mapping.Scope.Name() != k8smeta.RESTScopeNameNamespace {
		return false, "", nil
	}

	namespace = obj.GetNamespace()
	if namespace == "" {
		return false, "", nil
	}

	return r.isNamespaceTerminating(ctx, namespace, cache)
}

func (r *Processor) isNamespaceTerminating(
	ctx context.Context,
	namespace string,
	cache map[string]bool,
) (bool, string, error) {
	if namespace == "" {
		return false, namespace, nil
	}

	if terminating, ok := cache[namespace]; ok {
		return terminating, namespace, nil
	}

	ns := &corev1.Namespace{}
	if err := r.GatherClient.Get(ctx, types.NamespacedName{Name: namespace}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			cache[namespace] = true

			return true, namespace, nil
		}

		return false, namespace, err
	}

	terminating := ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating
	cache[namespace] = terminating

	return terminating, namespace, nil
}

// Track opaque content-write versions rather than publishing hashes of rendered
// manifests, which could expose low-entropy Secret values to status readers.
func appliedHealthReference(result ssa.ApplyResult, previous *meta.ResourceHealthReference) *meta.ResourceHealthReference {
	if previous != nil && !result.ContentChanged && previous.UID == result.UID && previous.Generation == result.Generation {
		return previous
	}

	digest := sha256.Sum256([]byte(string(result.UID) + "/" + result.ContentVersion))

	return &meta.ResourceHealthReference{UID: result.UID, Generation: result.Generation, Digest: hex.EncodeToString(digest[:])}
}

func generatorOriginSuffix(origin string) (string, int, bool) {
	genIdx := strings.Index(origin, "/generator-")
	if genIdx <= 0 {
		return "", 0, false
	}

	rest := origin[genIdx+len("/generator-"):]
	dashIdx := strings.IndexByte(rest, '-')

	if dashIdx <= 0 || dashIdx == len(rest)-1 {
		return "", 0, false
	}

	if _, err := strconv.Atoi(rest[:dashIdx]); err != nil {
		return "", 0, false
	}

	suffix, err := strconv.Atoi(rest[dashIdx+1:])
	if err != nil || suffix < 0 {
		return "", 0, false
	}

	return origin[:genIdx+len("/generator-")+dashIdx+1], suffix, true
}

func managedFieldsDedupKey(entry metav1.ManagedFieldsEntry) (string, metav1.ManagedFieldsOperationType, string, string) {
	apiVersion := ""
	if entry.Operation == metav1.ManagedFieldsOperationUpdate {
		apiVersion = entry.APIVersion
	}

	return entry.Manager, entry.Operation, entry.Subresource, apiVersion
}

func mergeCollidingManagedFieldEntry(
	existing metav1.ManagedFieldsEntry,
	incoming metav1.ManagedFieldsEntry,
) (metav1.ManagedFieldsEntry, error) {
	if existing.APIVersion != incoming.APIVersion {
		return metav1.ManagedFieldsEntry{}, fmt.Errorf(
			"colliding field manager %q spans incompatible API versions (%q vs %q)",
			incoming.Manager, existing.APIVersion, incoming.APIVersion,
		)
	}

	if existing.FieldsType != "FieldsV1" || incoming.FieldsType != "FieldsV1" || existing.FieldsV1 == nil || incoming.FieldsV1 == nil {
		return metav1.ManagedFieldsEntry{}, fmt.Errorf(
			"colliding field manager %q lacks mergeable FieldsV1 ownership sets",
			incoming.Manager,
		)
	}

	var lhs, rhs fieldpath.Set

	if err := lhs.FromJSON(existing.FieldsV1.GetRawReader()); err != nil {
		return metav1.ManagedFieldsEntry{}, fmt.Errorf(
			"decoding existing FieldsV1 for colliding manager %q: %w",
			incoming.Manager, err,
		)
	}

	if err := rhs.FromJSON(incoming.FieldsV1.GetRawReader()); err != nil {
		return metav1.ManagedFieldsEntry{}, fmt.Errorf(
			"decoding incoming FieldsV1 for colliding manager %q: %w",
			incoming.Manager, err,
		)
	}

	rawUnion, err := lhs.Union(&rhs).ToJSON()
	if err != nil {
		return metav1.ManagedFieldsEntry{}, fmt.Errorf(
			"encoding merged FieldsV1 union for colliding manager %q: %w",
			incoming.Manager, err,
		)
	}

	merged := incoming
	if merged.Time == nil {
		merged.Time = existing.Time
	}

	merged.FieldsV1 = metav1.NewFieldsV1(string(rawUnion))

	return merged, nil
}

func (p *Processor) renameFieldManagersInPlace(
	ctx context.Context,
	c client.Client,
	target *unstructured.Unstructured,
	batch *targetMigrationBatch,
	validator *migrationStatusValidator,
) error {
	if batch == nil || len(batch.renames) == 0 {
		return nil
	}

	actual := &unstructured.Unstructured{}
	actual.SetGroupVersionKind(target.GroupVersionKind())
	actual.SetName(target.GetName())
	actual.SetNamespace(target.GetNamespace())

	attempt := 0

	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		attempt++

		if err := c.Get(ctx, client.ObjectKeyFromObject(actual), actual); err != nil {
			return client.IgnoreNotFound(err)
		}

		renames := batch.renames

		if attempt > 1 || (validator != nil && validator.readStatus != nil) {
			revalidated, done, err := p.revalidateBatchRenames(ctx, actual, batch, attempt > 1, validator)
			if err != nil {
				return err
			}

			if done {
				return nil
			}

			renames = revalidated
		}

		fields := actual.GetManagedFields()
		changed := false

		for i := range fields {
			if next, ok := renames[fields[i].Manager]; ok && next != fields[i].Manager {
				fields[i].Manager = next
				changed = true
			}
		}

		if !changed {
			return nil
		}

		type managerKey struct {
			manager     string
			operation   metav1.ManagedFieldsOperationType
			subresource string
			apiVersion  string
		}

		deduped := make([]metav1.ManagedFieldsEntry, 0, len(fields))
		seen := make(map[managerKey]int, len(fields))

		for i := range fields {
			mgr, op, sub, ver := managedFieldsDedupKey(fields[i])

			mk := managerKey{
				manager:     mgr,
				operation:   op,
				subresource: sub,
				apiVersion:  ver,
			}

			if prevIdx, exists := seen[mk]; exists {
				mergedEntry, mergeErr := mergeCollidingManagedFieldEntry(deduped[prevIdx], fields[i])
				if mergeErr != nil {
					return mergeErr
				}

				deduped[prevIdx] = mergedEntry

				continue
			}

			seen[mk] = len(deduped)
			deduped = append(deduped, fields[i])
		}

		rawPatch, err := clt.JSONPatchesToRawPatch([]clt.JSONPatch{
			{Operation: clt.JSONPatchReplace, Path: "/metadata/resourceVersion", Value: actual.GetResourceVersion()},
			{Operation: clt.JSONPatchReplace, Path: "/metadata/managedFields", Value: deduped},
		})
		if err != nil {
			return err
		}

		err = c.Patch(
			ctx,
			actual,
			client.RawPatch(types.JSONPatchType, rawPatch),
			client.FieldOwner(meta.ResourceControllerFieldOwnerPrefix()),
		)

		return client.IgnoreNotFound(err)
	})
}

type migrationStatusValidator struct {
	processor        *Processor
	readStatus       func(context.Context) (meta.ProcessedItems, error)
	fieldOwnerPrefix string
	accByTarget      map[string]Accumulator
	itemsByTarget    map[string]meta.ProcessedItems
	loaded           bool
	notFound         bool
}

func newMigrationStatusValidator(p *Processor, acc Accumulator, opts ProcessorOptions) *migrationStatusValidator {
	if opts.ReadStatus == nil {
		return nil
	}

	accByTarget := make(map[string]Accumulator, len(acc))

	for k, item := range acc {
		if item == nil {
			continue
		}

		if _, _, ok := generatorOriginSuffix(item.Resource.Origin); !ok {
			continue
		}

		tKey := p.canonicalResourceIDKey(item.Resource, false)
		sub := accByTarget[tKey]

		if sub == nil {
			sub = make(Accumulator, 2)
			accByTarget[tKey] = sub
		}

		sub[k] = item
	}

	return &migrationStatusValidator{
		processor:        p,
		readStatus:       opts.ReadStatus,
		fieldOwnerPrefix: opts.FieldOwnerPrefix,
		accByTarget:      accByTarget,
	}
}

func (v *migrationStatusValidator) load(ctx context.Context, forceRefresh bool) error {
	if v.loaded && !forceRefresh {
		return nil
	}

	latestItems, err := v.readStatus(ctx)
	if err != nil {
		if apierrors.IsNotFound(err) {
			v.loaded = true
			v.notFound = true
			v.itemsByTarget = nil

			return nil
		}

		return err
	}

	byTarget := make(map[string]meta.ProcessedItems, len(latestItems))

	for i := range latestItems {
		if _, _, ok := generatorOriginSuffix(latestItems[i].Origin); !ok {
			continue
		}

		tKey := v.processor.canonicalTargetKey(latestItems[i])
		byTarget[tKey] = append(byTarget[tKey], latestItems[i])
	}

	v.itemsByTarget = byTarget
	v.notFound = false
	v.loaded = true

	return nil
}

func (v *migrationStatusValidator) recomputeTargetRenames(
	ctx context.Context,
	targetKey string,
	liveMgrs map[string]struct{},
	forceRefresh bool,
) (map[string]string, bool, error) {
	if err := v.load(ctx, forceRefresh); err != nil {
		return nil, false, err
	}

	if v.notFound {
		return nil, true, nil
	}

	targetItems := append(meta.ProcessedItems(nil), v.itemsByTarget[targetKey]...)
	if len(targetItems) == 0 {
		return nil, true, nil
	}

	targetAcc := v.accByTarget[targetKey]
	liveByTarget := map[string]map[string]struct{}{
		targetKey: liveMgrs,
	}
	targetItems = v.processor.deduplicateAliasedGeneratorItems(targetItems, targetAcc, v.fieldOwnerPrefix, liveByTarget)
	targetItems = v.processor.filterUnappliedBridgeItemsWithLive(targetItems, targetAcc, v.fieldOwnerPrefix, liveByTarget)
	freshPlans := v.processor.collectGeneratorMigrationPlans(targetItems, targetAcc, v.fieldOwnerPrefix, liveByTarget)
	recomputed := make(map[string]string, len(freshPlans))

	for _, fp := range freshPlans {
		if fp.needsRename {
			recomputed[fp.oldOwner] = fp.newOwner
		}
	}

	return recomputed, len(recomputed) == 0, nil
}

func isBatchChainCompletedOnLive(batch *targetMigrationBatch, liveMgrs map[string]struct{}) bool {
	if len(batch.plans) == 0 {
		return false
	}

	for _, plan := range batch.plans {
		_, srcOwned := liveMgrs[plan.oldOwner]
		_, isAlsoDst := batch.dstOwners[plan.oldOwner]

		if srcOwned && !isAlsoDst {
			return false
		}

		if _, dstOwned := liveMgrs[plan.newOwner]; !dstOwned {
			return false
		}
	}

	return true
}

func isBatchExpectedPreMigrationLive(batch *targetMigrationBatch, liveMgrs map[string]struct{}) bool {
	for _, plan := range batch.plans {
		if _, srcOwned := liveMgrs[plan.oldOwner]; !srcOwned {
			return false
		}
	}

	return true
}

func (p *Processor) revalidateBatchRenames(
	ctx context.Context,
	actual *unstructured.Unstructured,
	batch *targetMigrationBatch,
	isRetry bool,
	validator *migrationStatusValidator,
) (map[string]string, bool, error) {
	liveMgrs := make(map[string]struct{}, len(actual.GetManagedFields()))
	for _, mf := range actual.GetManagedFields() {
		liveMgrs[mf.Manager] = struct{}{}
	}

	if isBatchChainCompletedOnLive(batch, liveMgrs) {
		return nil, true, nil
	}

	if validator != nil && validator.readStatus != nil {
		forceRefresh := isRetry || !isBatchExpectedPreMigrationLive(batch, liveMgrs)

		return validator.recomputeTargetRenames(ctx, batch.targetKey, liveMgrs, forceRefresh)
	}

	return batch.renames, false, nil
}

type generatorMigrationKey struct {
	gvkKey    string
	namespace string
	tenant    string
	prefix    string
}

type indexedOldGenerator struct {
	idx    int
	suffix int
	live   bool
}

type indexedNewGenerator struct {
	item   *AccumulatorItem
	suffix int
}

type generatorMigrationPlan struct {
	idx         int
	dstResource gvk.ResourceID
	oldOwner    string
	newOwner    string
	needsBridge bool
	needsRename bool
}

type targetMigrationBatch struct {
	targetKey     string
	sampleIdx     int
	renames       map[string]string
	dstOwners     map[string]struct{}
	plans         []generatorMigrationPlan
	deferredPlans []generatorMigrationPlan
}

func (p *Processor) isOldGeneratorLive(
	item meta.ObjectReferenceStatus,
	fieldOwnerPrefix string,
	liveByTarget map[string]map[string]struct{},
) bool {
	if liveByTarget != nil {
		if mgrs, inspected := liveByTarget[p.canonicalTargetKey(item)]; inspected {
			_, owns := mgrs[fieldOwnerPrefix+"/"+item.FieldOwner("")]

			return owns
		}
	}

	return item.Created || !item.LastApply.IsZero()
}

func selectOldGeneratorsForPairing(oldList []indexedOldGenerator, limit int) []indexedOldGenerator {
	slices.SortFunc(oldList, func(a, b indexedOldGenerator) int {
		return cmp.Compare(a.suffix, b.suffix)
	})

	if len(oldList) <= limit {
		return oldList
	}

	liveCount := 0

	for _, entry := range oldList {
		if entry.live {
			liveCount++
		}
	}

	if liveCount == 0 || liveCount == len(oldList) {
		return oldList[:limit]
	}

	selected := make([]indexedOldGenerator, 0, limit)

	for _, entry := range oldList {
		if entry.live && len(selected) < limit {
			selected = append(selected, entry)
		}
	}

	for _, entry := range oldList {
		if !entry.live && len(selected) < limit {
			selected = append(selected, entry)
		}
	}

	slices.SortFunc(selected, func(a, b indexedOldGenerator) int {
		return cmp.Compare(a.suffix, b.suffix)
	})

	return selected
}

func isCanonicalOldSuffixLayout(oldList []indexedOldGenerator) bool {
	slices.SortFunc(oldList, func(a, b indexedOldGenerator) int {
		return cmp.Compare(a.suffix, b.suffix)
	})

	for i := range oldList {
		if oldList[i].suffix != i {
			return false
		}
	}

	return true
}

func (p *Processor) collectGeneratorMigrationPlans(
	processed meta.ProcessedItems,
	acc Accumulator,
	fieldOwnerPrefix string,
	liveByTarget map[string]map[string]struct{},
) []generatorMigrationPlan {
	oldGroups := make(map[generatorMigrationKey][]indexedOldGenerator)
	hasStale := false

	for i := range processed {
		prefix, suffix, ok := generatorOriginSuffix(processed[i].Origin)
		if !ok {
			continue
		}

		if !hasStale && acc[processed[i].GetKey("")] == nil {
			hasStale = true
		}

		mk := generatorMigrationKey{
			gvkKey:    p.canonicalTargetKey(processed[i]),
			namespace: processed[i].Namespace,
			tenant:    processed[i].Tenant,
			prefix:    prefix,
		}
		oldGroups[mk] = append(oldGroups[mk], indexedOldGenerator{
			idx:    i,
			suffix: suffix,
			live:   p.isOldGeneratorLive(processed[i], fieldOwnerPrefix, liveByTarget),
		})
	}

	if len(oldGroups) == 0 {
		return nil
	}

	newGroups := make(map[generatorMigrationKey][]indexedNewGenerator, len(oldGroups))
	hasGainedOrNonCanonical := false

	for _, item := range acc {
		if item == nil {
			continue
		}

		prefix, suffix, ok := generatorOriginSuffix(item.Resource.Origin)
		if !ok {
			continue
		}

		mk := generatorMigrationKey{
			gvkKey:    p.canonicalResourceIDKey(item.Resource, false),
			namespace: item.Resource.Namespace,
			tenant:    item.Resource.Tenant,
			prefix:    prefix,
		}
		if _, tracked := oldGroups[mk]; !tracked {
			continue
		}

		newGroups[mk] = append(newGroups[mk], indexedNewGenerator{item: item, suffix: suffix})
	}

	if !hasStale {
		for mk, oldList := range oldGroups {
			if len(newGroups[mk]) > len(oldList) || !isCanonicalOldSuffixLayout(oldList) {
				hasGainedOrNonCanonical = true

				break
			}
		}

		if !hasGainedOrNonCanonical {
			return nil
		}
	}

	var plans []generatorMigrationPlan

	for mk, oldList := range oldGroups {
		newList := newGroups[mk]
		if len(newList) == 0 {
			continue
		}

		slices.SortFunc(newList, func(a, b indexedNewGenerator) int {
			return cmp.Compare(a.suffix, b.suffix)
		})

		limit := min(len(oldList), len(newList))
		pairedOld := selectOldGeneratorsForPairing(oldList, limit)

		for j := range limit {
			oldEntry := pairedOld[j]
			oldItem := processed[oldEntry.idx]
			dst := newList[j].item

			if oldItem.ResourceID == dst.Resource {
				continue
			}

			oldOwner := fieldOwnerPrefix + "/" + oldItem.FieldOwner("")
			newOwner := fieldOwnerPrefix + "/" + dst.Resource.FieldOwner("")

			plans = append(plans, generatorMigrationPlan{
				idx:         oldEntry.idx,
				dstResource: dst.Resource,
				oldOwner:    oldOwner,
				newOwner:    newOwner,
				needsBridge: oldEntry.live,
				needsRename: oldEntry.live && oldOwner != newOwner,
			})
		}
	}

	slices.SortFunc(plans, func(a, b generatorMigrationPlan) int {
		return cmp.Compare(a.idx, b.idx)
	})

	return plans
}

func isConditionProtected(cond meta.ObjectReferenceStatusCondition) bool {
	if cond.Policy != nil {
		return cond.Policy.IsProtected()
	}

	return cond.Created
}

func publishMigrationBridge(
	ctx context.Context,
	processed *meta.ProcessedItems,
	plans []generatorMigrationPlan,
	forcePublish bool,
	publish func(context.Context, meta.ProcessedItems) error,
) error {
	if publish == nil {
		return nil
	}

	bridge := make(meta.ProcessedItems, len(*processed), len(*processed)+len(plans))
	copy(bridge, *processed)

	indexByID := make(map[gvk.ResourceID]int, len(bridge)+len(plans))
	for i := range bridge {
		if _, exists := indexByID[bridge[i].ResourceID]; !exists {
			indexByID[bridge[i].ResourceID] = i
		}
	}

	added := false

	for _, plan := range plans {
		if !plan.needsBridge {
			continue
		}

		added = true
		bridged := (*processed)[plan.idx]
		bridged.ResourceID = plan.dstResource

		if idx, exists := indexByID[bridged.ResourceID]; exists {
			existing := bridge[idx]
			existingApplied := existing.Created || !existing.LastApply.IsZero()

			// Preserve a live overlapping source owner's applied state and stronger
			// protection snapshot while the pre-rename authorization bridge is active.
			if existingApplied && isConditionProtected(existing.ObjectReferenceStatusCondition) && !isConditionProtected(bridged.ObjectReferenceStatusCondition) {
				continue
			}

			if existingApplied && !bridged.Created && bridged.LastApply.IsZero() {
				continue
			}

			bridge[idx].ObjectReferenceStatusCondition = bridged.ObjectReferenceStatusCondition

			continue
		}

		indexByID[bridged.ResourceID] = len(bridge)
		bridge = append(bridge, bridged)
	}

	if !added && !forcePublish {
		return nil
	}

	return publish(ctx, bridge)
}

type migrationGroupSummary struct {
	hasStale     bool
	hasInAcc     bool
	oldCount     int
	newCount     int
	hasApplied   bool
	hasUnapplied bool
	suffixes     []int
}

func (gs *migrationGroupSummary) hasNonCanonicalLayout() bool {
	if gs == nil || len(gs.suffixes) == 0 {
		return false
	}

	slices.Sort(gs.suffixes)

	for i, s := range gs.suffixes {
		if s != i {
			return true
		}
	}

	return false
}

func (gs *migrationGroupSummary) requiresLiveInspection() bool {
	if gs == nil || gs.newCount <= 0 {
		return false
	}

	if !gs.hasStale && gs.newCount <= gs.oldCount && !gs.hasNonCanonicalLayout() {
		return false
	}

	if gs.hasInAcc {
		return true
	}

	return gs.hasUnapplied || gs.oldCount > gs.newCount
}

func (p *Processor) collectLiveInspectionTargets(
	processed meta.ProcessedItems,
	acc Accumulator,
) map[string]int {
	groups := make(map[generatorMigrationKey]*migrationGroupSummary)

	for i := range processed {
		item := processed[i]

		prefix, suffix, ok := generatorOriginSuffix(item.Origin)
		if !ok {
			continue
		}

		mk := generatorMigrationKey{
			gvkKey:    p.canonicalTargetKey(item),
			namespace: item.Namespace,
			tenant:    item.Tenant,
			prefix:    prefix,
		}

		gs := groups[mk]
		if gs == nil {
			gs = &migrationGroupSummary{}
			groups[mk] = gs
		}

		gs.oldCount++
		gs.suffixes = append(gs.suffixes, suffix)

		applied := item.Created || !item.LastApply.IsZero()
		if applied {
			gs.hasApplied = true
		} else {
			gs.hasUnapplied = true
		}

		if acc[item.GetKey("")] == nil {
			gs.hasStale = true
		} else {
			gs.hasInAcc = true
		}
	}

	for _, item := range acc {
		if item == nil {
			continue
		}

		prefix, _, ok := generatorOriginSuffix(item.Resource.Origin)
		if !ok {
			continue
		}

		mk := generatorMigrationKey{
			gvkKey:    p.canonicalResourceIDKey(item.Resource, false),
			namespace: item.Resource.Namespace,
			tenant:    item.Resource.Tenant,
			prefix:    prefix,
		}
		if gs := groups[mk]; gs != nil {
			gs.newCount++
		}
	}

	candidateTargets := make(map[string]int)

	for i := range processed {
		item := processed[i]

		prefix, _, ok := generatorOriginSuffix(item.Origin)
		if !ok {
			continue
		}

		gs := groups[generatorMigrationKey{
			gvkKey:    p.canonicalTargetKey(item),
			namespace: item.Namespace,
			tenant:    item.Tenant,
			prefix:    prefix,
		}]
		if !gs.requiresLiveInspection() {
			continue
		}

		targetKey := p.canonicalTargetKey(item)
		if _, seen := candidateTargets[targetKey]; !seen {
			candidateTargets[targetKey] = i
		}
	}

	return candidateTargets
}

func (p *Processor) canonicalResourceIDKey(ref gvk.ResourceID, clusterScoped bool) string {
	var mapper k8smeta.RESTMapper
	if p != nil {
		mapper = p.Mapper
	}

	return gvk.PhysicalResourceKey(mapper, ref, clusterScoped)
}

func (p *Processor) canonicalTargetKey(item meta.ObjectReferenceStatus) string {
	return p.canonicalResourceIDKey(item.ResourceID, item.ClusterScoped)
}

type liveTargetSnapshot struct {
	managers      map[string]map[string]struct{}
	objects       map[string]*unstructured.Unstructured
	liveProtected map[string]bool
}

func (p *Processor) fetchLiveTargetManagers(
	ctx context.Context,
	c client.Client,
	processed *meta.ProcessedItems,
	candidateTargets map[string]int,
	itemErrors *int,
) (liveTargetSnapshot, bool) {
	snap := liveTargetSnapshot{
		managers:      make(map[string]map[string]struct{}, len(candidateTargets)),
		objects:       make(map[string]*unstructured.Unstructured, len(candidateTargets)),
		liveProtected: make(map[string]bool, len(candidateTargets)),
	}

	for targetKey, sampleIdx := range candidateTargets {
		sample := (*processed)[sampleIdx]

		obj, err := p.objectForProcessedItem(sample)
		if err != nil {
			_ = failAndRecord(processed, itemErrors, sample, "resolving resource scope failed: ", err)

			return liveTargetSnapshot{}, false
		}

		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			if apierrors.IsNotFound(err) {
				snap.managers[targetKey] = map[string]struct{}{}

				continue
			}

			_ = failAndRecord(processed, itemErrors, sample, "verifying live generator ownership failed: ", err)

			return liveTargetSnapshot{}, false
		}

		fields := obj.GetManagedFields()
		mgrs := make(map[string]struct{}, len(fields))

		for j := range fields {
			mgrs[fields[j].Manager] = struct{}{}
		}

		lbls := obj.GetLabels()
		snap.managers[targetKey] = mgrs
		snap.objects[targetKey] = obj
		snap.liveProtected[targetKey] = lbls[meta.ReplicationProtectionLabel] == meta.ValueTrue ||
			lbls[meta.ProtectedByCapsuleLabel] == meta.ValueControllerReplications
	}

	return snap, true
}

func (p *Processor) filterUnappliedBridgeItemsWithLive(
	items meta.ProcessedItems,
	acc Accumulator,
	fieldOwnerPrefix string,
	liveByTarget map[string]map[string]struct{},
) meta.ProcessedItems {
	if len(items) < 2 || len(liveByTarget) == 0 {
		return items
	}

	groupState := make(map[generatorMigrationKey]struct {
		hasStale bool
		hasLive  bool
	})

	for i := range items {
		item := items[i]

		prefix, _, hasOrigin := generatorOriginSuffix(item.Origin)
		if !hasOrigin {
			continue
		}

		mk := generatorMigrationKey{
			gvkKey:    p.canonicalTargetKey(item),
			namespace: item.Namespace,
			tenant:    item.Tenant,
			prefix:    prefix,
		}
		st := groupState[mk]

		if acc[item.GetKey("")] == nil {
			st.hasStale = true
		}

		if mgrs, inspected := liveByTarget[p.canonicalTargetKey(item)]; inspected && len(mgrs) > 0 {
			if _, owns := mgrs[fieldOwnerPrefix+"/"+item.FieldOwner("")]; owns {
				st.hasLive = true
			}
		}

		groupState[mk] = st
	}

	filtered := items[:0]

	for i := range items {
		item := items[i]

		if p.dropUnappliedBridgeItem(item, acc, fieldOwnerPrefix, liveByTarget, groupState) {
			continue
		}

		filtered = append(filtered, item)
	}

	return filtered
}

func (p *Processor) dropUnappliedBridgeItem(
	item meta.ObjectReferenceStatus,
	acc Accumulator,
	fieldOwnerPrefix string,
	liveByTarget map[string]map[string]struct{},
	groupState map[generatorMigrationKey]struct {
		hasStale bool
		hasLive  bool
	},
) bool {
	if acc[item.GetKey("")] == nil {
		return false
	}

	prefix, _, ok := generatorOriginSuffix(item.Origin)
	if !ok {
		return false
	}

	st := groupState[generatorMigrationKey{
		gvkKey:    p.canonicalTargetKey(item),
		namespace: item.Namespace,
		tenant:    item.Tenant,
		prefix:    prefix,
	}]
	if !st.hasStale || !st.hasLive {
		return false
	}

	mgrs, inspected := liveByTarget[p.canonicalTargetKey(item)]
	if !inspected {
		return false
	}

	owner := fieldOwnerPrefix + "/" + item.FieldOwner("")
	_, owns := mgrs[owner]

	return !owns
}

func mergeAliasedGeneratorItem(dst *meta.ObjectReferenceStatus, donor meta.ObjectReferenceStatus, preferDonorID bool) {
	if preferDonorID {
		dst.ResourceID = donor.ResourceID
		dst.ClusterScoped = donor.ClusterScoped
	}

	if !dst.Created && donor.Created {
		dst.Created = true
	}

	if dst.LastApply.IsZero() && !donor.LastApply.IsZero() {
		dst.LastApply = donor.LastApply
	}

	if isConditionProtected(donor.ObjectReferenceStatusCondition) && !isConditionProtected(dst.ObjectReferenceStatusCondition) {
		dst.Policy = donor.Policy.DeepCopy()
	} else if dst.Policy == nil && donor.Policy != nil {
		dst.Policy = donor.Policy.DeepCopy()
	}

	if dst.Status != metav1.ConditionTrue && donor.Status == metav1.ConditionTrue {
		dst.Status = donor.Status
		dst.Message = donor.Message
	}
}

func (p *Processor) deduplicateAliasedGeneratorItems(
	items meta.ProcessedItems,
	acc Accumulator,
	fieldOwnerPrefix string,
	liveByTarget map[string]map[string]struct{},
) meta.ProcessedItems {
	if len(items) < 2 {
		return items
	}

	type aliasKey struct {
		targetKey string
		owner     string
	}

	seen := make(map[aliasKey]int, len(items))
	out := make(meta.ProcessedItems, 0, len(items))

	for i := range items {
		item := items[i]
		if _, _, ok := generatorOriginSuffix(item.Origin); !ok {
			out = append(out, item)

			continue
		}

		ak := aliasKey{
			targetKey: p.canonicalTargetKey(item),
			owner:     fieldOwnerPrefix + "/" + item.FieldOwner(""),
		}

		prevIdx, exists := seen[ak]
		if !exists {
			seen[ak] = len(out)
			out = append(out, item)

			continue
		}

		prevInAcc := acc != nil && acc[out[prevIdx].GetKey("")] != nil
		curInAcc := acc != nil && acc[item.GetKey("")] != nil
		ownerLive := false

		if liveByTarget != nil {
			if mgrs, inspected := liveByTarget[ak.targetKey]; inspected {
				_, ownerLive = mgrs[ak.owner]
			}
		}

		// When the aliased field owner is live on the target, keep the stale/pre-rename
		// ResourceID as canonical so incomplete version-changing bridges still recover
		// remaining renames; once the old owner is gone on live, prefer the desired ID.
		var preferCurID bool
		if ownerLive {
			preferCurID = prevInAcc && !curInAcc
		} else {
			preferCurID = curInAcc && !prevInAcc
		}

		mergeAliasedGeneratorItem(&out[prevIdx], item, preferCurID)
	}

	return out
}

func desiredPolicyForTargetItem(item meta.ObjectReferenceStatus, dst *AccumulatorItem) *apiruntime.ResourceTemplatePolicy {
	if item.Policy != nil {
		return item.Policy
	}

	if dst == nil || dst.Objects == nil {
		return nil
	}

	for i := range *dst.Objects {
		if pol := (*dst.Objects)[i].Policy; pol != nil {
			return processedPolicy(pol)
		}
	}

	return nil
}

func (p *Processor) recoverLostAppliedEvidence(
	processed *meta.ProcessedItems,
	plans []generatorMigrationPlan,
	acc Accumulator,
	snap liveTargetSnapshot,
) bool {
	if processed == nil || len(snap.objects) == 0 {
		return false
	}

	recovered := false
	now := metav1.Now()

	for _, plan := range plans {
		if !plan.needsBridge {
			continue
		}

		item := &(*processed)[plan.idx]
		targetKey := p.canonicalTargetKey(*item)
		obj := snap.objects[targetKey]

		if obj == nil {
			continue
		}

		if !item.Created && item.LastApply.IsZero() {
			if ts := clt.LastApplyTimeForManager(obj, plan.oldOwner); ts != nil && !ts.IsZero() {
				item.LastApply = *ts
			} else {
				item.LastApply = now
			}

			recovered = true
		}

		if item.Policy == nil {
			if snap.liveProtected[targetKey] {
				// Preserve live protection in the temporary status bridge even when
				// the desired policy removes protection (Protect=false), so admission
				// authorizes the configured ServiceAccount's rename/apply PATCH against
				// the still-protected live object before Apply writes the new policy.
				item.Policy = &apiruntime.ResourceTemplatePolicy{Protect: new(true)}
				recovered = true
			} else if pol := desiredPolicyForTargetItem(*item, acc[plan.dstResource.GetKey("")]); pol != nil {
				item.Policy = pol
				recovered = true
			}
		}
	}

	return recovered
}

func (p *Processor) prepareGeneratorMigrationState(
	ctx context.Context,
	c client.Client,
	processed *meta.ProcessedItems,
	acc Accumulator,
	fieldOwnerPrefix string,
	itemErrors *int,
) (liveTargetSnapshot, bool) {
	if processed == nil || len(*processed) == 0 {
		return liveTargetSnapshot{}, true
	}

	if c == nil {
		*processed = p.deduplicateAliasedGeneratorItems(*processed, acc, fieldOwnerPrefix, nil)

		return liveTargetSnapshot{}, true
	}

	candidateTargets := p.collectLiveInspectionTargets(*processed, acc)
	if len(candidateTargets) == 0 {
		*processed = p.deduplicateAliasedGeneratorItems(*processed, acc, fieldOwnerPrefix, nil)

		return liveTargetSnapshot{}, true
	}

	snap, ok := p.fetchLiveTargetManagers(ctx, c, processed, candidateTargets, itemErrors)
	if !ok {
		return liveTargetSnapshot{}, false
	}

	*processed = p.deduplicateAliasedGeneratorItems(*processed, acc, fieldOwnerPrefix, snap.managers)
	*processed = p.filterUnappliedBridgeItemsWithLive(*processed, acc, fieldOwnerPrefix, snap.managers)

	return snap, true
}

type batchCompletionIndex struct {
	createdTargets  map[string]bool
	desiredByTarget map[string][]gvk.ResourceID
	indexByID       map[gvk.ResourceID]int
}

func (p *Processor) buildBatchCompletionIndex(
	processed meta.ProcessedItems,
	acc Accumulator,
) *batchCompletionIndex {
	idx := &batchCompletionIndex{
		createdTargets:  make(map[string]bool, len(processed)),
		desiredByTarget: make(map[string][]gvk.ResourceID, len(acc)),
		indexByID:       make(map[gvk.ResourceID]int, len(processed)),
	}

	for i := range processed {
		if _, exists := idx.indexByID[processed[i].ResourceID]; !exists {
			idx.indexByID[processed[i].ResourceID] = i
		}

		if processed[i].Created {
			idx.createdTargets[p.canonicalTargetKey(processed[i])] = true
		}
	}

	for _, item := range acc {
		if item == nil {
			continue
		}

		if _, _, ok := generatorOriginSuffix(item.Resource.Origin); !ok {
			continue
		}

		targetKey := p.canonicalResourceIDKey(item.Resource, false)
		idx.desiredByTarget[targetKey] = append(idx.desiredByTarget[targetKey], item.Resource)
	}

	return idx
}

func (idx *batchCompletionIndex) remapPlan(processed *meta.ProcessedItems, planIdx int, dst gvk.ResourceID) {
	oldID := (*processed)[planIdx].ResourceID
	(*processed)[planIdx].ResourceID = dst

	if cur, ok := idx.indexByID[oldID]; ok && cur == planIdx {
		delete(idx.indexByID, oldID)
	}

	idx.indexByID[dst] = planIdx
}

func (p *Processor) applyCompletedBatchPlans(
	processed *meta.ProcessedItems,
	batch *targetMigrationBatch,
	idx *batchCompletionIndex,
) {
	for _, plan := range batch.plans {
		idx.remapPlan(processed, plan.idx, plan.dstResource)
	}

	for _, plan := range batch.deferredPlans {
		idx.remapPlan(processed, plan.idx, plan.dstResource)
	}

	if !idx.createdTargets[batch.targetKey] {
		return
	}

	// Propagate Created=true provenance to newly added or previously unapplied
	// same-target generator documents after a successful target rename so
	// owner-only / Adopt=false applies do not reject a Capsule-created target.
	for _, res := range idx.desiredByTarget[batch.targetKey] {
		if pos, exists := idx.indexByID[res]; exists {
			if !(*processed)[pos].Created {
				(*processed)[pos].Created = true
			}

			continue
		}

		idx.indexByID[res] = len(*processed)
		*processed = append(*processed, meta.ObjectReferenceStatus{
			ResourceID: res,
			Type:       meta.ReadyCondition,
			Created:    true,
		})
	}
}

func (p *Processor) migrateGeneratorOrigins(
	ctx context.Context,
	c client.Client,
	processed *meta.ProcessedItems,
	acc Accumulator,
	opts ProcessorOptions,
) int {
	if processed == nil || len(*processed) == 0 || len(acc) == 0 {
		return 0
	}

	itemErrors := 0

	snap, ok := p.prepareGeneratorMigrationState(ctx, c, processed, acc, opts.FieldOwnerPrefix, &itemErrors)
	if !ok {
		return itemErrors
	}

	plans := p.collectGeneratorMigrationPlans(*processed, acc, opts.FieldOwnerPrefix, snap.managers)
	if len(plans) == 0 {
		return 0
	}

	recoveredApplied := p.recoverLostAppliedEvidence(processed, plans, acc, snap)

	if err := publishMigrationBridge(ctx, processed, plans, recoveredApplied, opts.PublishStatus); err != nil {
		for _, plan := range plans {
			if plan.needsBridge {
				_ = failAndRecord(processed, &itemErrors, (*processed)[plan.idx], "publishing generator migration status bridge failed: ", err)
			}
		}

		return itemErrors
	}

	batches := make(map[string]*targetMigrationBatch)

	var (
		batchOrder        []string
		nonRenameByTarget = make(map[string][]generatorMigrationPlan)
	)

	for _, plan := range plans {
		targetKey := p.canonicalTargetKey((*processed)[plan.idx])

		if !plan.needsRename || c == nil {
			nonRenameByTarget[targetKey] = append(nonRenameByTarget[targetKey], plan)

			continue
		}

		batch, exists := batches[targetKey]

		if !exists {
			batch = &targetMigrationBatch{
				targetKey: targetKey,
				sampleIdx: plan.idx,
				renames:   make(map[string]string),
				dstOwners: make(map[string]struct{}),
			}
			batches[targetKey] = batch

			batchOrder = append(batchOrder, targetKey)
		}

		batch.renames[plan.oldOwner] = plan.newOwner
		batch.dstOwners[plan.newOwner] = struct{}{}
		batch.plans = append(batch.plans, plan)
	}

	for targetKey, deferred := range nonRenameByTarget {
		if batch, exists := batches[targetKey]; exists {
			batch.deferredPlans = append(batch.deferredPlans, deferred...)

			continue
		}

		for _, plan := range deferred {
			(*processed)[plan.idx].ResourceID = plan.dstResource
		}
	}

	var (
		validator       *migrationStatusValidator
		completionIndex *batchCompletionIndex
	)

	if len(batchOrder) > 0 {
		validator = newMigrationStatusValidator(p, acc, opts)
		completionIndex = p.buildBatchCompletionIndex(*processed, acc)
	}

	for _, targetKey := range batchOrder {
		batch := batches[targetKey]
		sample := (*processed)[batch.sampleIdx]

		obj, err := p.objectForProcessedItem(sample)
		if err != nil {
			for _, plan := range batch.plans {
				_ = failAndRecord(processed, &itemErrors, (*processed)[plan.idx], "resolving resource scope failed: ", err)
			}

			continue
		}

		if err := p.renameFieldManagersInPlace(ctx, c, obj, batch, validator); err != nil {
			for _, plan := range batch.plans {
				_ = failAndRecord(processed, &itemErrors, (*processed)[plan.idx], "migrating generator field owner failed: ", err)
			}

			continue
		}

		p.applyCompletedBatchPlans(processed, batch, completionIndex)
	}

	return itemErrors
}
