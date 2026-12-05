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

	"github.com/projectcapsule/capsule/pkg/api/meta"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	clt "github.com/projectcapsule/capsule/pkg/runtime/client"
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
	itemErrors := 0

	for _, item := range *processed {
		if _, exists := acc[item.GetKey("")]; exists {
			continue
		}

		if item.LastApply.IsZero() {
			processed.RemoveItem(item)

			continue
		}

		obj, err := p.objectForProcessedItem(item)
		if failAndRecord(processed, &itemErrors, item, "resolving resource scope failed: ", err) {
			continue
		}

		if p.pruneProcessedItem(ctx, log, c, processed, opts, item, obj, &itemErrors) {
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
	itemErrors *int,
) bool {
	if item.Policy != nil && item.Policy.ShouldOrphan() {
		fieldOwner := opts.FieldOwnerPrefix + "/" + item.FieldOwner("")

		err := p.resourceManager().Orphan(ctx, c, obj, fieldOwner, opts.Owner)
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

		log.V(4).Info("successfully applied item", "item", obj.Origin.Origin, "version", result.LastApply)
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

func renameFieldManagersInPlace(
	ctx context.Context,
	c client.Client,
	target *unstructured.Unstructured,
	renames map[string]string,
) error {
	if len(renames) == 0 {
		return nil
	}

	actual := &unstructured.Unstructured{}
	actual.SetGroupVersionKind(target.GroupVersionKind())
	actual.SetName(target.GetName())
	actual.SetNamespace(target.GetNamespace())

	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(actual), actual); err != nil {
			return client.IgnoreNotFound(err)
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
		}

		deduped := make([]metav1.ManagedFieldsEntry, 0, len(fields))
		seen := make(map[managerKey]int, len(fields))

		for i := range fields {
			mk := managerKey{
				manager:     fields[i].Manager,
				operation:   fields[i].Operation,
				subresource: fields[i].Subresource,
			}
			if prevIdx, exists := seen[mk]; exists {
				deduped[prevIdx] = fields[i]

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

type generatorMigrationKey struct {
	gvkKey string
	tenant string
	prefix string
}

type indexedOldGenerator struct {
	idx    int
	suffix int
}

type indexedNewGenerator struct {
	item   *AccumulatorItem
	suffix int
}

type generatorMigrationPlan struct {
	idx       int
	dstOrigin string
	oldOwner  string
	newOwner  string
	needsLive bool
}

type targetMigrationBatch struct {
	sampleIdx int
	renames   map[string]string
	plans     []generatorMigrationPlan
}

func collectGeneratorMigrationPlans(
	processed meta.ProcessedItems,
	acc Accumulator,
	fieldOwnerPrefix string,
) []generatorMigrationPlan {
	genCount := 0
	hasStale := false

	for i := range processed {
		if _, _, ok := generatorOriginSuffix(processed[i].Origin); ok {
			genCount++

			if !hasStale && acc[processed[i].GetKey("")] == nil {
				hasStale = true
			}
		}
	}

	if genCount == 0 || !hasStale {
		return nil
	}

	oldGroups := make(map[generatorMigrationKey][]indexedOldGenerator, genCount)

	for i := range processed {
		prefix, suffix, ok := generatorOriginSuffix(processed[i].Origin)
		if !ok {
			continue
		}

		mk := generatorMigrationKey{
			gvkKey: processed[i].GetGVKKey(""),
			tenant: processed[i].Tenant,
			prefix: prefix,
		}
		oldGroups[mk] = append(oldGroups[mk], indexedOldGenerator{idx: i, suffix: suffix})
	}

	newGroups := make(map[generatorMigrationKey][]indexedNewGenerator, len(oldGroups))

	for _, item := range acc {
		if item == nil {
			continue
		}

		prefix, suffix, ok := generatorOriginSuffix(item.Resource.Origin)
		if !ok {
			continue
		}

		mk := generatorMigrationKey{
			gvkKey: item.Resource.GetGVKKey(""),
			tenant: item.Resource.Tenant,
			prefix: prefix,
		}
		if _, tracked := oldGroups[mk]; !tracked {
			continue
		}

		newGroups[mk] = append(newGroups[mk], indexedNewGenerator{item: item, suffix: suffix})
	}

	var plans []generatorMigrationPlan

	for mk, oldList := range oldGroups {
		newList := newGroups[mk]
		if len(newList) == 0 {
			continue
		}

		slices.SortFunc(oldList, func(a, b indexedOldGenerator) int {
			return cmp.Compare(a.suffix, b.suffix)
		})
		slices.SortFunc(newList, func(a, b indexedNewGenerator) int {
			return cmp.Compare(a.suffix, b.suffix)
		})

		limit := min(len(oldList), len(newList))
		for j := range limit {
			oldItem := processed[oldList[j].idx]
			dst := newList[j].item

			if oldItem.Origin == dst.Resource.Origin {
				continue
			}

			plans = append(plans, generatorMigrationPlan{
				idx:       oldList[j].idx,
				dstOrigin: dst.Resource.Origin,
				oldOwner:  fieldOwnerPrefix + "/" + oldItem.FieldOwner(""),
				newOwner:  fieldOwnerPrefix + "/" + dst.Resource.FieldOwner(""),
				needsLive: oldItem.Created || !oldItem.LastApply.IsZero(),
			})
		}
	}

	slices.SortFunc(plans, func(a, b generatorMigrationPlan) int {
		return cmp.Compare(a.idx, b.idx)
	})

	return plans
}

func publishMigrationBridge(
	ctx context.Context,
	processed *meta.ProcessedItems,
	plans []generatorMigrationPlan,
	publish func(context.Context, meta.ProcessedItems) error,
) error {
	if publish == nil {
		return nil
	}

	bridge := make(meta.ProcessedItems, len(*processed), len(*processed)+len(plans))
	copy(bridge, *processed)

	hasLive := false

	for _, plan := range plans {
		if !plan.needsLive {
			continue
		}

		hasLive = true
		bridged := (*processed)[plan.idx]
		bridged.Origin = plan.dstOrigin
		bridge.UpdateItem(bridged)
	}

	if !hasLive {
		return nil
	}

	return publish(ctx, bridge)
}

type bridgeGroupFlags struct {
	hasStale bool
	hasInAcc bool
}

func collectBridgeCandidateTargets(
	processed meta.ProcessedItems,
	acc Accumulator,
) (map[generatorMigrationKey]bridgeGroupFlags, map[string]int) {
	groups := make(map[generatorMigrationKey]bridgeGroupFlags)

	for i := range processed {
		item := processed[i]

		prefix, _, ok := generatorOriginSuffix(item.Origin)
		if !ok {
			continue
		}

		mk := generatorMigrationKey{
			gvkKey: item.GetGVKKey(""),
			tenant: item.Tenant,
			prefix: prefix,
		}
		gf := groups[mk]

		if acc[item.GetKey("")] == nil {
			gf.hasStale = true
		} else if item.Created || !item.LastApply.IsZero() {
			gf.hasInAcc = true
		}

		groups[mk] = gf
	}

	candidateTargets := make(map[string]int)

	for i := range processed {
		item := processed[i]

		prefix, _, ok := generatorOriginSuffix(item.Origin)
		if !ok {
			continue
		}

		gf := groups[generatorMigrationKey{
			gvkKey: item.GetGVKKey(""),
			tenant: item.Tenant,
			prefix: prefix,
		}]
		if !gf.hasStale || !gf.hasInAcc {
			continue
		}

		targetKey := targetGVKKey(item)
		if _, seen := candidateTargets[targetKey]; !seen {
			candidateTargets[targetKey] = i
		}
	}

	return groups, candidateTargets
}

func targetGVKKey(item meta.ObjectReferenceStatus) string {
	ref := item.ResourceID
	if item.ClusterScoped {
		ref.Namespace = ""
	}

	return ref.GetGVKKey("")
}

func (p *Processor) fetchLiveTargetManagers(
	ctx context.Context,
	c client.Client,
	processed *meta.ProcessedItems,
	candidateTargets map[string]int,
	itemErrors *int,
) (map[string]map[string]struct{}, bool) {
	liveByTarget := make(map[string]map[string]struct{}, len(candidateTargets))

	for targetKey, sampleIdx := range candidateTargets {
		sample := (*processed)[sampleIdx]

		obj, err := p.objectForProcessedItem(sample)
		if err != nil {
			_ = failAndRecord(processed, itemErrors, sample, "resolving resource scope failed: ", err)

			return nil, false
		}

		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}

			_ = failAndRecord(processed, itemErrors, sample, "verifying live generator ownership failed: ", err)

			return nil, false
		}

		fields := obj.GetManagedFields()
		if len(fields) == 0 {
			continue
		}

		mgrs := make(map[string]struct{}, len(fields))
		for j := range fields {
			mgrs[fields[j].Manager] = struct{}{}
		}

		liveByTarget[targetKey] = mgrs
	}

	return liveByTarget, true
}

func (p *Processor) stripUnappliedBridgeEntries(
	ctx context.Context,
	c client.Client,
	processed *meta.ProcessedItems,
	acc Accumulator,
	fieldOwnerPrefix string,
	itemErrors *int,
) bool {
	if c == nil || processed == nil || len(*processed) < 2 {
		return true
	}

	groups, candidateTargets := collectBridgeCandidateTargets(*processed, acc)
	if len(candidateTargets) == 0 {
		return true
	}

	liveByTarget, ok := p.fetchLiveTargetManagers(ctx, c, processed, candidateTargets, itemErrors)
	if !ok {
		return false
	}

	if len(liveByTarget) == 0 {
		return true
	}

	groupHasLiveOwner := make(map[generatorMigrationKey]bool, len(groups))

	for i := range *processed {
		item := (*processed)[i]

		prefix, _, hasOrigin := generatorOriginSuffix(item.Origin)
		if !hasOrigin {
			continue
		}

		mgrs := liveByTarget[targetGVKKey(item)]
		if len(mgrs) == 0 {
			continue
		}

		owner := fieldOwnerPrefix + "/" + item.FieldOwner("")
		if _, owns := mgrs[owner]; owns {
			groupHasLiveOwner[generatorMigrationKey{
				gvkKey: item.GetGVKKey(""),
				tenant: item.Tenant,
				prefix: prefix,
			}] = true
		}
	}

	filtered := (*processed)[:0]

	for i := range *processed {
		item := (*processed)[i]

		if dropUnappliedBridgeItem(item, acc, fieldOwnerPrefix, liveByTarget, groupHasLiveOwner) {
			continue
		}

		filtered = append(filtered, item)
	}

	*processed = filtered

	return true
}

func dropUnappliedBridgeItem(
	item meta.ObjectReferenceStatus,
	acc Accumulator,
	fieldOwnerPrefix string,
	liveByTarget map[string]map[string]struct{},
	groupHasLiveOwner map[generatorMigrationKey]bool,
) bool {
	if !item.Created && item.LastApply.IsZero() {
		return false
	}

	if acc[item.GetKey("")] == nil {
		return false
	}

	prefix, _, ok := generatorOriginSuffix(item.Origin)
	if !ok {
		return false
	}

	mk := generatorMigrationKey{
		gvkKey: item.GetGVKKey(""),
		tenant: item.Tenant,
		prefix: prefix,
	}
	if !groupHasLiveOwner[mk] {
		return false
	}

	mgrs := liveByTarget[targetGVKKey(item)]
	owner := fieldOwnerPrefix + "/" + item.FieldOwner("")
	_, owns := mgrs[owner]

	return !owns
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
	if !p.stripUnappliedBridgeEntries(ctx, c, processed, acc, opts.FieldOwnerPrefix, &itemErrors) {
		return itemErrors
	}

	plans := collectGeneratorMigrationPlans(*processed, acc, opts.FieldOwnerPrefix)
	if len(plans) == 0 {
		return 0
	}

	if err := publishMigrationBridge(ctx, processed, plans, opts.PublishStatus); err != nil {
		for _, plan := range plans {
			if plan.needsLive {
				_ = failAndRecord(processed, &itemErrors, (*processed)[plan.idx], "publishing generator migration status bridge failed: ", err)
			}
		}

		return itemErrors
	}

	batches := make(map[string]*targetMigrationBatch)

	var batchOrder []string

	for _, plan := range plans {
		if !plan.needsLive || c == nil {
			(*processed)[plan.idx].Origin = plan.dstOrigin

			continue
		}

		oldItem := (*processed)[plan.idx]

		ref := oldItem.ResourceID

		if oldItem.ClusterScoped {
			ref.Namespace = ""
		}

		targetKey := ref.GetGVKKey("")
		batch, exists := batches[targetKey]

		if !exists {
			batch = &targetMigrationBatch{
				sampleIdx: plan.idx,
				renames:   make(map[string]string),
			}
			batches[targetKey] = batch

			batchOrder = append(batchOrder, targetKey)
		}

		batch.renames[plan.oldOwner] = plan.newOwner
		batch.plans = append(batch.plans, plan)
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

		if err := renameFieldManagersInPlace(ctx, c, obj, batch.renames); err != nil {
			for _, plan := range batch.plans {
				_ = failAndRecord(processed, &itemErrors, (*processed)[plan.idx], "migrating generator field owner failed: ", err)
			}

			continue
		}

		for _, plan := range batch.plans {
			(*processed)[plan.idx].Origin = plan.dstOrigin
		}
	}

	return itemErrors
}
