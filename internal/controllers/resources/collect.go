// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package resources

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/processor"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
	"github.com/projectcapsule/capsule/pkg/runtime/sanitize"
	tpl "github.com/projectcapsule/capsule/pkg/template"
	"github.com/projectcapsule/capsule/pkg/tenant"
	"github.com/projectcapsule/capsule/pkg/utils"
)

type Collector struct {
	selectors              *cache.LabelSelectorCache
	gatherClient           client.Reader
	mapper                 k8smeta.RESTMapper
	contextSanitizeOptions sanitize.SanitizeOptions
	objectSanitizeOptions  sanitize.SanitizeOptions
	reservedLabelSet       map[string]struct{}
}

type CollectorOptions struct {
	Sources                      *processor.SourceObjects
	AllowClusterScopedObjects    bool
	AllowCrossNamespaceSelection bool
	Accumulator                  processor.Accumulator
	Iterator                     CollectorIteratorOptions
	ReplicationContext           map[string]any
	ValidatorNamespaces          tpl.NamespaceValidator
	preserveOwnerReferences      bool
}

type CollectorIteratorOptions struct {
	Labels         map[string]string
	Annotations    map[string]string
	FastContext    map[string]string
	FastContextAny map[string]any
}

func NewCollectorIteratorOptions(
	tnt *capsulev1beta2.Tenant,
	ns *corev1.Namespace,
	spec capsulev1beta2.ResourceSpec,
) CollectorIteratorOptions {
	opts := CollectorIteratorOptions{}

	opts.FastContext = tenant.FastContextForTenantAndNamespace(tnt, ns)

	labels, annotations := GatherAdditionalMetadata(spec, opts.FastContext)
	opts.Labels = labels
	opts.Annotations = annotations

	return opts
}

func NewCollector(c client.Reader, mapper k8smeta.RESTMapper) Collector {
	return Collector{
		selectors:    cache.NewLabelSelectorCache(),
		gatherClient: c,
		mapper:       mapper,
		contextSanitizeOptions: sanitize.SanitizeOptions{
			StripUID:           false,
			StripManagedFields: true,
			StripLastApplied:   true,
			StripStatus:        false,
		},
		objectSanitizeOptions: sanitize.DefaultSanitizeOptions(),
		reservedLabelSet: map[string]struct{}{
			meta.ResourcesLabel:           {},
			meta.CreatedByCapsuleLabel:    {},
			meta.ManagedByCapsuleLabel:    {},
			meta.NewManagedByCapsuleLabel: {},
		},
	}
}

// With this function we are attempting to collect all the unstructured items
// No Interacting is done with the kubernetes regarding applying etc.
//

func (co *Collector) Collect(
	ctx context.Context,
	c client.Client,
	opts CollectorOptions,
	tnt *capsulev1beta2.Tenant,
	resourceIndex string,
	spec capsulev1beta2.ResourceSpec,
	ns *corev1.Namespace,
) (err error) {
	log := log.FromContext(ctx)

	var syncErr error

	// Only generators consume the full context. Raw items use the fast context,
	// and copied resources do not need a template context at all.
	var tplContext tpl.ReferenceContext
	if len(spec.Generators) > 0 {
		tplContext, err = co.gatherTemplateContext(ctx, c, opts, tnt, spec, ns)
		if err != nil {
			return err
		}

		log.V(7).Info("available context", "context", tplContext)
	}

	authoredOpts := opts
	authoredOpts.preserveOwnerReferences = true

	// Run Raw Items
	for rawIndex, item := range spec.RawItems {
		log.V(5).Info("processing raw item", "index", rawIndex)

		p, rawError := co.handleRawItem(ctx, c, opts, item, ns)
		if rawError != nil {
			syncErr = errors.Join(syncErr, rawError)

			continue
		}

		log.V(7).Info("evaluated raw item", "object", p)

		rawError = co.AddToAccumulation(tnt, ns, authoredOpts, spec, p, resourceIndex+"/raw-"+strconv.Itoa(rawIndex), true)
		if rawError != nil {
			syncErr = errors.Join(syncErr, rawError)

			continue
		}
	}

	// Run Generators
	for generatorIndex, item := range spec.Generators {
		log.V(5).Info("processing generator item", "index", generatorIndex)

		p, genError := co.handleGeneratorItem(ctx, c, generatorIndex, item, ns, tplContext)
		if genError != nil {
			syncErr = errors.Join(syncErr, genError)

			continue
		}

		log.V(5).Info("loaded resources", "amount", len(p))

		originCounts := make(map[string]int, len(p))

		for _, o := range p {
			if o == nil {
				continue
			}

			targetNamespace := o.GetNamespace()
			if !authoredOpts.AllowCrossNamespaceSelection && ns != nil {
				targetNamespace = ns.GetName()
			}

			objGK := o.GroupVersionKind().GroupKind()
			targetGroup := objGK.Group
			targetResource := objGK.Kind

			if co.mapper != nil {
				if mapping, mapErr := co.mapper.RESTMapping(objGK, o.GroupVersionKind().Version); mapErr == nil && mapping != nil {
					targetGroup = mapping.Resource.Group
					targetResource = mapping.Resource.Resource
				}
			}

			targetKey := targetGroup + "\x1f" + targetResource + "\x1f" + targetNamespace + "\x1f" + o.GetName()
			occurrence := originCounts[targetKey]
			originCounts[targetKey] = occurrence + 1

			genError = co.AddToAccumulation(tnt, ns, authoredOpts, spec, o, resourceIndex+"/generator-"+strconv.Itoa(generatorIndex)+"-"+strconv.Itoa(occurrence), true)
			if genError != nil {
				syncErr = errors.Join(syncErr, genError)

				continue
			}
		}
	}

	return syncErr
}

// Add an item to the accumulator
// Mainly handles conflicts.
func (co *Collector) AddToAccumulation(
	tnt *capsulev1beta2.Tenant,
	ns *corev1.Namespace,
	opts CollectorOptions,
	spec capsulev1beta2.ResourceSpec,
	obj *unstructured.Unstructured,
	origin string,
	combine bool,
) (err error) {
	if obj == nil {
		return err
	}

	if err := co.validateClusterScopedObjectAllowed(opts, obj); err != nil {
		return err
	}

	tntName := ""
	if tnt != nil {
		tntName = tnt.GetName()
	}

	resource := gvk.NewResourceID(obj, tntName, origin)

	if !combine {
		if _, k := opts.Accumulator[resource.GetKey("")]; k {
			return nil
		}
	}

	if !opts.AllowCrossNamespaceSelection && ns != nil {
		obj.SetNamespace(ns.GetName())
	}

	if len(opts.Iterator.Labels) > 0 {
		dst := obj.GetLabels()
		if dst == nil {
			dst = make(map[string]string, len(opts.Iterator.Labels))
		}

		maps.Copy(dst, opts.Iterator.Labels)
		obj.SetLabels(dst)

		meta.SetFilteredLabels(obj, co.reservedLabelSet)
	}

	if len(opts.Iterator.Annotations) > 0 {
		dst := obj.GetAnnotations()
		if dst == nil {
			dst = make(map[string]string, len(opts.Iterator.Annotations))
		}

		maps.Copy(dst, opts.Iterator.Annotations)

		obj.SetAnnotations(dst)
	}

	sanitizeOptions := co.objectSanitizeOptions
	if opts.preserveOwnerReferences {
		sanitizeOptions.StripOwnerreferences = false
	}

	sanitize.SanitizeUnstructured(obj, sanitizeOptions)

	processor.AccumulatorAdd(opts.Accumulator, resource, processor.AccumulatorObject{
		Object: obj,
		Policy: spec.Policy,
		Origin: gvk.TenantResourceIDWithOrigin{
			TenantResourceID: gvk.TenantResourceID{
				Tenant: tntName,
			},
			Origin: origin,
		},
	})

	return nil
}

// CollectForNamespace collects the items of a single ResourceSpec targeting the given Namespace,
// replicating into it the already loaded source objects.
//
// The given options are used as a template: the iterator is always derived from the target
// Namespace, thus callers are not required to prepare it.
func (co *Collector) CollectForNamespace(
	ctx context.Context,
	c client.Client,
	opts CollectorOptions,
	tnt capsulev1beta2.Tenant,
	resourceIndex string,
	spec capsulev1beta2.ResourceSpec,
	sources map[gvk.ResourceKey]*unstructured.Unstructured,
	target *corev1.Namespace,
) error {
	log := log.FromContext(ctx)

	opts.Iterator = NewCollectorIteratorOptions(&tnt, target, spec)

	for _, obj := range sources {
		if obj.GetNamespace() == target.GetName() {
			continue
		}

		// Rejected upfront, before imposing the target Namespace on a copy which could never
		// be applied as such.
		if err := co.validateClusterScopedObjectAllowed(opts, obj); err != nil {
			return err
		}

		replica := obj.DeepCopy()
		replica.SetNamespace(target.GetName())

		log.V(4).Info(
			"adding replication for namespaced item",
			"name", replica.GetName(),
			"namespace", replica.GetNamespace(),
			"kind", replica.GetKind(),
		)

		if err := co.AddToAccumulation(&tnt, target, opts, spec, replica, "replica", false); err != nil {
			return err
		}
	}

	return co.Collect(ctx, c, opts, &tnt, resourceIndex, spec, target)
}

func (co *Collector) CollectNamespacedItems(
	ctx context.Context,
	c client.Client,
	opts CollectorOptions,
	spec capsulev1beta2.ResourceSpec,
	ns *corev1.Namespace,
	tnt capsulev1beta2.Tenant,
) (items map[gvk.ResourceKey]*unstructured.Unstructured, err error) {
	var totalError error

	seen := make(map[gvk.ResourceKey]*unstructured.Unstructured)
	targets := make(map[gvk.ResourceKey]string)

	log := log.FromContext(ctx)
	tntNamespaces := sets.NewString(tnt.Status.Namespaces...)

	namespace := ""
	if !opts.AllowCrossNamespaceSelection && ns != nil {
		namespace = ns.GetName()
	}

	// A TenantResource is created by a TenantOwner, and potentially, they could point to a resource in a non-owned
	// Namespace: this must be blocked by checking it this is the case.
	if !opts.AllowCrossNamespaceSelection && !tntNamespaces.Has(namespace) {
		err = fmt.Errorf("cross-namespace selection is not allowed. Referring a Namespace (%s) that is not part of the given Tenant (allowed %s)", namespace, tntNamespaces)

		return nil, err
	}

	selector, err := getSelectorForCreatedResourcesExclusion()
	if err != nil {
		return nil, err
	}

	for _, item := range spec.NamespacedItems {
		// Render once so source selection and selector-label removal use the same keys.
		reference, err := item.LoadTemplated(opts.Iterator.FastContext)
		if err != nil {
			totalError = errors.Join(totalError, err)

			continue
		}

		p, err := reference.LoadResources(ctx, c, co.mapper, namespace, []labels.Selector{selector}, nil, opts.AllowClusterScopedObjects, opts.ValidatorNamespaces)
		if err != nil {
			totalError = errors.Join(totalError, err)

			continue
		}

		// Remove the keys from the result by which they were sourced.
		filterKeys := meta.LabelSelectorKeys(reference.Selector)

		for _, o := range p {
			// Keep the source identity until target collection decides whether to skip it.
			k, ok := gvk.KeyFromUnstructured(o)
			if ok {
				if _, already := seen[k]; already {
					log.V(6).Info("skipping duplicate loaded resource",
						"gvk", schema.GroupVersionKind{Group: k.Group, Version: k.Version, Kind: k.Kind}.String(),
						"namespace", k.Namespace,
						"name", k.Name,
					)

					continue
				}

				if err := checkSourceCollision(targets, k); err != nil {
					return nil, err
				}

				opts.Sources.Insert(k)

				log.V(6).Info("loaded resource",
					"gvk", schema.GroupVersionKind{Group: k.Group, Version: k.Version, Kind: k.Kind}.String(),
					"namespace", k.Namespace,
					"name", k.Name,
				)

				meta.SetFilteredLabels(o, filterKeys)
				// Strip source-only fields once, before each target deep-copies the source.
				sanitize.SanitizeUnstructured(o, co.objectSanitizeOptions)

				seen[k] = o
			} else {
				log.V(4).Info("resource missing identity; cannot dedupe reliably",
					"apiVersion", o.GetAPIVersion(), "kind", o.GetKind(), "namespace", o.GetNamespace(), "name", o.GetName(),
				)
			}
		}
	}

	return seen, totalError
}

// Distinct inputs with one physical destination identity have no defined precedence.
func checkSourceCollision(targets map[gvk.ResourceKey]string, source gvk.ResourceKey) error {
	target := gvk.ResourceKey{Group: source.Group, Kind: source.Kind, Name: source.Name}
	if namespace, exists := targets[target]; exists && namespace != source.Namespace {
		first, second := namespace, source.Namespace
		if first > second {
			first, second = second, first
		}

		return fmt.Errorf("ambiguous replication sources for %s/%s %q in namespaces %q and %q", source.Group, source.Kind, source.Name, first, second)
	}

	targets[target] = source.Namespace

	return nil
}

// Allows templating in.
func GatherAdditionalMetadata(
	spec capsulev1beta2.ResourceSpec,
	fastContext map[string]string,
) (labels map[string]string, annotations map[string]string) {
	md := spec.AdditionalMetadata
	if md == nil {
		return labels, annotations
	}

	if len(md.Labels) > 0 {
		labels = tpl.FastTemplateMap(md.Labels, fastContext)
	}

	if len(md.Annotations) > 0 {
		annotations = tpl.FastTemplateMap(md.Annotations, fastContext)
	}

	return labels, annotations
}

func (co *Collector) gatherTemplateContext(
	ctx context.Context,
	c client.Client,
	opts CollectorOptions,
	tnt *capsulev1beta2.Tenant,
	spec capsulev1beta2.ResourceSpec,
	ns *corev1.Namespace,
) (tpl.ReferenceContext, error) {
	tplContext := tpl.ReferenceContext{}

	if spec.Context != nil {
		namespace := ""
		if ns != nil {
			namespace = ns.GetName()
		}

		var err error

		tplContext, err = spec.Context.GatherContext(
			ctx,
			c,
			co.mapper,
			opts.Iterator.FastContext,
			namespace,
			nil,
			opts.ValidatorNamespaces,
		)
		if err != nil {
			return nil, err
		}
	}

	if opts.ReplicationContext != nil {
		tplContext[replicationContextKey] = opts.ReplicationContext
	}

	if tnt != nil {
		// Drop managed fields before conversion to avoid expanding their JSON into maps.
		// A shallow copy is sufficient: conversion owns the maps that sanitization edits.
		contextTenant := *tnt
		if co.contextSanitizeOptions.StripManagedFields {
			contextTenant.ManagedFields = nil
		}

		tCtx, err := tenant.NewTenantContext(&contextTenant, c.Scheme(), co.contextSanitizeOptions)
		if err != nil {
			return nil, err
		}

		tplContext["tenant"] = tCtx
	}

	if ns != nil {
		contextNamespace := *ns
		if co.contextSanitizeOptions.StripManagedFields {
			contextNamespace.ManagedFields = nil
		}

		nsMap, err := utils.ToUnstructuredMap(&contextNamespace)
		if err != nil {
			return nil, err
		}

		sanitize.SanitizeUnstructured(&unstructured.Unstructured{Object: nsMap}, co.contextSanitizeOptions)

		tplContext["namespace"] = nsMap
	}

	return tplContext, nil
}

// Ensures the given object can take part to the accumulation:
//   - a cluster-scoped object is accumulated only when the specification allows it;
//   - a cluster-scoped object is never accumulated for a target Namespace, since stamping
//     the target on it would track the very same object once per Namespace. Beside being
//     applied over and over, pruning any of those entries would delete the object the
//     remaining Namespaces are still referring to.
//
// Cluster-scoped objects remain replicable through the None and Tenant scopes, which impose
// no target Namespace at all.
func (co *Collector) validateClusterScopedObjectAllowed(opts CollectorOptions, obj *unstructured.Unstructured) error {
	if opts.AllowClusterScopedObjects {
		return nil
	}

	isNamespaced, err := tpl.IsNamespacedGVK(co.mapper, obj.GetAPIVersion(), obj.GetKind())
	if err != nil {
		return err
	}

	if !isNamespaced {
		return fmt.Errorf("cluster-scoped kind %s/%s is not allowed", obj.GetAPIVersion(), obj.GetKind())
	}

	return nil
}

// Handles a single generator item.
func (co *Collector) handleGeneratorItem(
	ctx context.Context,
	c client.Client,
	index int,
	item capsulev1beta2.TemplateItemSpec,
	ns *corev1.Namespace,
	tmplContext tpl.ReferenceContext,
) (processed []*unstructured.Unstructured, err error) {
	objs, err := tpl.RenderUnstructuredItems(tmplContext, item.MissingKey, item.Template)
	if err != nil {
		return nil, fmt.Errorf("error running generator: %w", err)
	}

	for _, obj := range objs {
		if ns != nil {
			obj.SetNamespace(ns.Name)
		}
	}

	return objs, nil
}

func (co *Collector) handleRawItem(
	ctx context.Context,
	c client.Client,
	opts CollectorOptions,
	item capsulev1beta2.RawExtension,
	ns *corev1.Namespace,
) (processed *unstructured.Unstructured, err error) {
	tmplString := tpl.FastTemplate(string(item.Raw), opts.Iterator.FastContext)

	obj := &unstructured.Unstructured{}
	if _, _, err := unstructured.UnstructuredJSONScheme.Decode([]byte(tmplString), nil, obj); err != nil {
		return nil, fmt.Errorf("decode unstructured: %w", err)
	}

	if ns != nil {
		obj.SetNamespace(ns.Name)
	}

	return obj, nil
}

// Builds the selector matching the Namespaces of the given Tenant which are targeted by
// the resource specification, allowing to evaluate a single Namespace without listing
// them all.
func (co *Collector) namespaceSelector(
	tnt capsulev1beta2.Tenant,
	resource capsulev1beta2.ResourceSpec,
) (labels.Selector, error) {
	selector := labels.NewSelector()

	if resource.NamespaceSelector != nil {
		var err error

		if co.selectors != nil {
			selector, err = co.selectors.GetOrCompile(resource.NamespaceSelector)
		} else {
			selector, err = metav1.LabelSelectorAsSelector(resource.NamespaceSelector)
		}

		if err != nil {
			return nil, fmt.Errorf("cannot create Namespace selector for Namespace filtering and resource replication: %w", err)
		}
	}

	// Resources can be replicated only on Namespaces belonging to the same Global:
	// preventing a boundary cross by enforcing the selection.
	tntRequirement, err := labels.NewRequirement(meta.TenantLabel, selection.Equals, []string{tnt.GetName()})
	if err != nil {
		return nil, fmt.Errorf("unable to create requirement for Namespace filtering and resource replication: %w", err)
	}

	return selector.Add(*tntRequirement), nil
}

func (co *Collector) selectedTenantNamespaces(
	ctx context.Context,
	log logr.Logger,
	tnt capsulev1beta2.Tenant,
	resource capsulev1beta2.ResourceSpec,
) (ns []*corev1.Namespace, err error) {
	selector, err := co.namespaceSelector(tnt, resource)
	if err != nil {
		log.Error(err, "cannot create selector for Namespace filtering and resource replication")

		return nil, err
	}

	// Selecting the targeted Namespace according to the TenantResource specification.
	namespaces := corev1.NamespaceList{}
	if err = co.gatherClient.List(ctx, &namespaces, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		log.Error(err, "cannot retrieve Namespaces for resource")

		return nil, err
	}

	log.V(5).Info("retrieved namespaces", "size", len(namespaces.Items))

	ns = make([]*corev1.Namespace, len(namespaces.Items))
	for i := range namespaces.Items {
		ns[i] = &namespaces.Items[i]
	}

	return ns, nil
}
