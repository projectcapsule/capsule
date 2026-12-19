// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package resources

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	gherrors "github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	cutils "github.com/projectcapsule/capsule/internal/controllers/utils"
	"github.com/projectcapsule/capsule/internal/metrics"
	caperrors "github.com/projectcapsule/capsule/pkg/api/errors"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/processor"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	tenantresourceindexer "github.com/projectcapsule/capsule/pkg/runtime/indexers/tenantresource"
	"github.com/projectcapsule/capsule/pkg/runtime/predicates"
	"github.com/projectcapsule/capsule/pkg/runtime/replication"
	"github.com/projectcapsule/capsule/pkg/runtime/ssa"
	tpl "github.com/projectcapsule/capsule/pkg/template"
	"github.com/projectcapsule/capsule/pkg/tenant"
)

type namespacedResourceController struct {
	sources *namespaceSourceIndex
	applied ssa.ApplyCache
	client  client.Client
	reader  client.Reader

	log           logr.Logger
	processor     processor.Processor
	collector     Collector
	configuration configuration.Configuration
	metrics       *metrics.TenantResourceRecorder
	clients       impersonatedClientLoader[*capsulev1beta2.TenantResource]

	impersonation *cache.ImpersonationCache
	conditions    *cache.CELCache
	triggers      *cache.PreparedReplicationTriggers
}

func (r *namespacedResourceController) SetupWithManager(mgr ctrl.Manager, ctrlConfig cutils.ControllerOptions) error {
	r.client = mgr.GetClient()
	r.reader = mgr.GetAPIReader()

	r.processor = processor.Processor{
		Applied:                      r.applied,
		ReplicationOwners:            ssa.NewReplicationOwnerResolver(mgr.GetClient(), mgr.GetAPIReader(), mgr.GetRESTMapper()),
		Conditions:                   r.conditions,
		Configuration:                r.configuration,
		AllowCrossNamespaceSelection: false,
		GatherClient:                 mgr.GetAPIReader(),
		Mapper:                       mgr.GetRESTMapper(),
	}
	r.collector = NewCollector(
		mgr.GetAPIReader(),
		mgr.GetRESTMapper(),
	)
	r.clients = impersonatedClientLoader[*capsulev1beta2.TenantResource]{
		client:        replicationClient{Client: r.client, reader: r.reader, identity: mgr.GetConfig()},
		configuration: r.configuration,
		impersonation: r.impersonation,
		resolve:       namespacedServiceAccount,
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("capsule/replications/tenantresource").
		For(
			&capsulev1beta2.TenantResource{},
			builder.WithPredicates(
				predicate.Or(
					predicate.GenerationChangedPredicate{},
					predicates.ReconcileRequestedPredicate{},
					healthApplicationInvalidated(),
				),
			),
		).
		Watches(
			&capsulev1beta2.TenantResource{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
				return []reconcile.Request{{Name: obj.GetName(), Namespace: obj.GetNamespace()}}
			}),
			builder.WithPredicates(predicates.NewTriggerRequestedPredicate(replication.TriggerAnnotation)),
		).
		Watches(
			&capsulev1beta2.TenantResource{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueDependentTenantResources),
			builder.WithPredicates(predicates.DependencyStateChangedPredicate{}),
		).
		Watches(
			&capsulev1beta2.CapsuleConfiguration{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAllResources),
			builder.WithPredicates(
				predicates.CapsuleConfigSpecImpersonationChangedPredicate{},
				predicates.NamesMatchingPredicate{Names: []string{ctrlConfig.ConfigurationName}},
			),
		).
		Watches(&corev1.Namespace{}, r.tenantNamespaceHandler(), builder.WithPredicates(healthNamespaceEvents())).
		Watches(
			&capsulev1beta2.Tenant{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueTenantResourcesForTenant),
			builder.WithPredicates(predicates.TenantNamespacesChangedPredicate{}),
		).
		Watches(&capsulev1beta2.TenantResource{}, replicationConditionHandler(r.metrics.RecordConditions, func(obj *capsulev1beta2.TenantResource) { r.metrics.DeleteMetrics(obj.Name, obj.Namespace) })).
		WithOptions(ctrlConfig.Runtime.ToControllerOptions()).
		Complete(r)
}

func (r *namespacedResourceController) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, err error) {
	log := ctrllog.FromContext(ctx)

	log.V(5).Info("start processing")

	tntResource := &capsulev1beta2.TenantResource{}
	if err := readReplicationSource(ctx, r.client, r.reader, request.NamespacedName, tntResource); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(5).Info("Request object not found, could have been deleted after reconcile request")

			return reconcile.Result{}, nil
		}

		return reconcile.Result{}, err
	}

	requeue := reconcile.Result{
		RequeueAfter: jitteredResync(tntResource.Spec.ResyncPeriod.Duration),
	}
	started := time.Now()

	triggerRequest := pendingTriggerRequest(tntResource, &tntResource.Spec.TenantResourceCommonSpec, &tntResource.Status.TenantResourceCommonStatus)

	originalFinalizers := slices.Clone(tntResource.Finalizers)
	manualRequest := tntResource.Annotations[meta.ReconcileAnnotation]

	var (
		statusErr        error
		healthDependency bool
		checkpoint       = &inventoryCheckpoint{}
	)

	//nolint:dupl
	defer func() {
		meta.RemoveReconcileTriggerAnnotation(tntResource)

		reconcileErr := err
		if statusErr != nil {
			reconcileErr = statusErr
		}

		finishTrigger(&tntResource.Status.TenantResourceCommonStatus, triggerRequest, started, reconcileErr)
		res.RequeueAfter = replicationRetryAfter(&tntResource.Spec.TenantResourceCommonSpec, res.RequeueAfter, reconcileErr, healthDependency || checkpoint.started)
		// Preserve the earliest outstanding periodic wakeup when another event
		// reconciles the same key before that deadline.
		if periodic := recordNextResync(tntResource, &tntResource.Spec.TenantResourceCommonSpec, &tntResource.Status.TenantResourceCommonStatus, requeue.RequeueAfter, time.Now()); periodic > 0 && res.RequeueAfter > 0 {
			res.RequeueAfter = min(res.RequeueAfter, periodic)
		}

		needsReconcile, uerr := r.updateStatus(ctx, tntResource, reconcileErr, checkpoint)
		if uerr != nil {
			if caperrors.IgnoreGone(uerr) {
				err = nil

				return
			}

			err = fmt.Errorf("cannot update tenantresource status: %w", uerr)

			return
		}

		if needsReconcile {
			res.RequeueAfter = time.Nanosecond
		}

		patchErr := patchReplicationMetadata(ctx, r.client, r.reader, tntResource, originalFinalizers, manualRequest)

		if e := patchErr; e != nil {
			if caperrors.IgnoreGone(e) {
				err = nil

				return
			}

			res = reconcile.Result{}
			err = gherrors.Wrap(e, "failed to patch TenantResource")

			return
		}

		// Controller-runtime should not receive handled reconciliation errors.
		err = nil
	}()

	// On Deletion these checks are skipped.
	//nolint:nestif
	if tntResource.DeletionTimestamp.IsZero() {
		if validationErr := validateReplicationChecks(tntResource, &tntResource.Spec.TenantResourceCommonSpec, true, r.triggers, r.conditions); validationErr != nil {
			statusErr = validationErr

			return requeue, nil
		}

		if tntResource.Spec.IsCordoned() {
			log.V(5).Info("tenant resource cordoned")

			return reconcile.Result{}, nil
		}

		for _, dep := range tntResource.Spec.DependsOn {
			d := &capsulev1beta2.TenantResource{}

			if getErr := r.client.Get(ctx, types.NamespacedName{
				Name:      dep.Name.String(),
				Namespace: tntResource.GetNamespace(),
			}, d); getErr != nil {
				if apierrors.IsNotFound(getErr) {
					statusErr = fmt.Errorf("dependency %s not found", dep.Name)
				} else {
					statusErr = getErr
				}

				return requeue, nil
			}

			healthDependency = healthDependency || d.Spec.HealthChecks.Enabled()

			if !replicationDependencyReady(d) {
				statusErr = fmt.Errorf("dependency %s not ready", dep.Name)

				return requeue, nil
			}
		}
	}

	// Load client must be first since it updates the new serviceaccount used which can then be directly
	// posted to the status.
	c, loadErr := r.loadClient(ctx, log, tntResource)
	if loadErr != nil {
		statusErr = gherrors.Wrap(loadErr, "failed to load serviceaccount client")

		return requeue, nil
	}

	// Best-Effort for Updating the status
	startTrigger(&tntResource.Status.TenantResourceCommonStatus, triggerRequest, started)

	if updateErr := r.updateReconcilingStatus(ctx, tntResource); updateErr != nil {
		if caperrors.IgnoreGone(updateErr) {
			return reconcile.Result{}, nil
		}

		log.Error(updateErr, "failed to update status")

		if triggerRequest != "" || tntResource.Spec.HealthChecks.Enabled() {
			statusErr = updateErr

			return requeue, nil
		}
	}

	if c == nil {
		statusErr = fmt.Errorf("received empty client for serviceaccount")

		return requeue, nil
	}

	checkpoint.start(tntResource.Status.ProcessedItems)
	statusErr = r.reconcile(ctx, c, tntResource, checkpoint)

	if len(tntResource.Status.ProcessedItems) > 0 {
		controllerutil.AddFinalizer(tntResource, meta.ControllerFinalizer)
	} else {
		controllerutil.RemoveFinalizer(tntResource, meta.ControllerFinalizer)
	}

	controllerutil.RemoveFinalizer(tntResource, meta.LegacyResourceFinalizer)

	return requeue, nil
}

func (r *namespacedResourceController) enqueueTenantResourcesForTenant(ctx context.Context, obj client.Object) []reconcile.Request {
	tnt, ok := obj.(*capsulev1beta2.Tenant)
	if !ok {
		return nil
	}

	seen := map[types.NamespacedName]struct{}{}
	out := make([]reconcile.Request, 0)

	for _, ns := range tnt.Status.Namespaces {
		list := &capsulev1beta2.TenantResourceList{}
		if err := r.client.List(ctx, list, client.InNamespace(ns)); err != nil {
			continue
		}

		for i := range list.Items {
			key := types.NamespacedName{
				Name:      list.Items[i].Name,
				Namespace: list.Items[i].Namespace,
			}
			if _, exists := seen[key]; exists {
				continue
			}

			seen[key] = struct{}{}

			out = append(out, reconcile.Request{NamespacedName: key})
		}
	}

	return out
}

func (r *namespacedResourceController) enqueueDependentTenantResources(
	ctx context.Context,
	obj client.Object,
) []ctrl.Request {
	changed, ok := obj.(*capsulev1beta2.TenantResource)
	if !ok {
		return nil
	}

	var list capsulev1beta2.TenantResourceList
	if err := r.client.List(
		ctx,
		&list,
		client.InNamespace(changed.Namespace),
		client.MatchingFields{tenantresourceindexer.NamespacedDependenciesFieldName: changed.Name},
	); err != nil {
		return nil
	}

	reqs := make([]ctrl.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}

	return reqs
}

// Requeue TenantResources if there is changes to namespaces of the same tenant
// We are not relying on the tenant status, as we might have a terminating lock caused by TenantResources.
func (r *namespacedResourceController) enqueueTenantResourcesForNamespace(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	ns, ok := obj.(*corev1.Namespace)
	if !ok {
		return nil
	}

	labelValue, err := tenant.TenantLabelValue(ns)
	if err != nil {
		r.log.Error(err, "failed to resolve tenant label for namespace", "namespace", ns.Name)

		return nil
	}

	if labelValue == "" {
		return nil
	}

	namespaces, err := tenant.ListTenantNamespacesByLabels(ctx, r.client, labelValue, nil)
	if err != nil {
		r.log.Error(err, "failed to list namespaces by tenant labels", "value", labelValue)

		return nil
	}

	requests := make([]reconcile.Request, 0, 16)
	seen := make(map[types.NamespacedName]struct{})

	nsSet := sets.New[string]()
	for i := range namespaces {
		nsSet.Insert(namespaces[i].Name)
	}

	items, err := r.sources.list(ctx, r.client, nsSet)
	if err != nil {
		r.log.Error(err, "failed to look up TenantResources")

		return nil
	}

	for j := range items {
		key := types.NamespacedName{
			Namespace: items[j].Namespace,
			Name:      items[j].Name,
		}

		if _, exists := seen[key]; exists {
			continue
		}

		seen[key] = struct{}{}

		requests = append(requests, reconcile.Request{NamespacedName: key})
	}

	return requests
}

//nolint:dupl
func (r *namespacedResourceController) enqueueAllResources(ctx context.Context, _ client.Object) []reconcile.Request {
	var list capsulev1beta2.TenantResourceList
	if err := r.client.List(ctx, &list); err != nil {
		r.log.V(1).Error(err, "unable to list TenantResources for config-triggered reconcile")

		return nil
	}

	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{
			Name:      list.Items[i].Name,
			Namespace: list.Items[i].Namespace,
		})
	}

	return reqs
}

func (r *namespacedResourceController) reconcile(
	ctx context.Context,
	c client.Client,
	tntResource *capsulev1beta2.TenantResource,
	checkpoint *inventoryCheckpoint,
) error {
	log := ctrllog.FromContext(ctx)

	// Adding the default value for the status
	if tntResource.Status.ProcessedItems == nil {
		tntResource.Status.ProcessedItems = make([]meta.ObjectReferenceStatus, 0)
	}

	// Retrieving the parent of the Tenant Resource:
	// can be owned, or being deployed in one of its Namespace.
	// we cant resolve via status.namespaces, as when a namespace is deleted it is no longer references by the tenant
	// causing a deletion blockade.
	ns := &corev1.Namespace{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: tntResource.GetNamespace()}, ns); err != nil {
		return err
	}

	tnt, err := tenant.GetTenantByOwnerreferences(ctx, r.client, ns.GetOwnerReferences())
	if err != nil {
		return err
	}

	if tnt == nil {
		log.Info("skipping sync, the current Namespace is not belonging to any Tenant")

		return nil
	}

	acc := processor.Accumulator{}
	sources := &processor.SourceObjects{}

	// Gather Resources
	if tntResource.DeletionTimestamp.IsZero() {
		err := r.gatherResources(
			ctx,
			c,
			log,
			tntResource,
			*tnt,
			acc,
			sources,
		)
		if err != nil {
			return err
		}
	}

	opts := replicationProcessorOptions(tntResource, &tntResource.Spec.TenantResourceCommonSpec, nil)
	opts.Sources = sources
	bindFullStatusCallbacks(
		&opts,
		r.client,
		r.reader,
		tntResource,
		func() *capsulev1beta2.TenantResource { return &capsulev1beta2.TenantResource{} },
		func(obj *capsulev1beta2.TenantResource) *capsulev1beta2.TenantResourceCommonStatus {
			return &obj.Status.TenantResourceCommonStatus
		},
		checkpoint,
	)

	return r.processor.Reconcile(
		ctx,
		log,
		c,
		&tntResource.Status.ProcessedItems,
		acc,
		opts,
	)
}

func (r *namespacedResourceController) gatherResources(
	ctx context.Context,
	c client.Client,
	log logr.Logger,
	tntResource *capsulev1beta2.TenantResource,
	tnt capsulev1beta2.Tenant,
	acc processor.Accumulator,
	sources *processor.SourceObjects,
) (err error) {
	replicationContext, err := newReplicationContext(tntResource)
	if err != nil {
		return err
	}

	opts := CollectorOptions{
		Sources:                      sources,
		Accumulator:                  acc,
		AllowCrossNamespaceSelection: false,
		AllowClusterScopedObjects:    false,
		ReplicationContext:           replicationContext,
		ValidatorNamespaces:          tpl.NewNamespaceValidator(false, sets.New[string](tnt.Status.Namespaces...)),
	}

	source := &corev1.Namespace{Name: tntResource.GetNamespace()}

	for resourceIndex, resource := range tntResource.Spec.Resources {
		// Source references use the parent's namespace; target collection derives its own context.
		if len(resource.NamespacedItems) > 0 {
			opts.Iterator = NewCollectorIteratorOptions(&tnt, source, resource)
		}

		objs, err := r.collector.CollectNamespacedItems(ctx, c, opts, resource, source, tnt)
		if err != nil {
			return err
		}

		for g := range objs {
			log.V(5).Info("found replication source object", "name", g.Name, "namespace", g.Namespace, "kind", g.Kind)
		}

		namespaces, err := r.collector.selectedTenantNamespaces(ctx, log, tnt, resource)
		if err != nil {
			return err
		}

		for _, innerNs := range namespaces {
			err = r.collector.CollectForNamespace(
				ctx,
				c,
				opts,
				tnt,
				strconv.Itoa(resourceIndex),
				resource,
				objs,
				innerNs,
			)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (r *namespacedResourceController) loadClient(
	ctx context.Context,
	log logr.Logger,
	tntResource *capsulev1beta2.TenantResource,
) (client.Client, error) {
	c, sa, err := r.clients.Load(ctx, log, tntResource)

	// The resolved identity is posted to the status even along a failure, as it states
	// which ServiceAccount the replication was attempted with.
	tntResource.Status.ServiceAccount = sa

	if err != nil {
		return nil, err
	}

	return c, nil
}

func (r *namespacedResourceController) updateReconcilingStatus(ctx context.Context, instance *capsulev1beta2.TenantResource) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() (err error) {
		latest := &capsulev1beta2.TenantResource{}
		if err = r.reader.Get(ctx, types.NamespacedName{Name: instance.GetName(), Namespace: instance.GetNamespace()}, latest); err != nil {
			return err
		}

		if latest.Status.ObservedGeneration == instance.GetGeneration() && reflect.DeepEqual(latest.Status.Trigger, instance.Status.Trigger) && reflect.DeepEqual(latest.Status.ServiceAccount, instance.Status.ServiceAccount) && !instance.Spec.HealthChecks.Enabled() {
			return nil
		}

		latest.Status.ServiceAccount = instance.Status.ServiceAccount
		latest.Status.Trigger = instance.Status.Trigger.DeepCopy()

		if instance.Spec.HealthChecks.Enabled() && latest.Status.Health != nil {
			latest.Status.Health.Applying = true
		}

		latest.Status.Conditions.UpdateConditionByType(meta.NewReadyConditionReconcilingReason(instance))

		if err := r.client.Status().Update(ctx, latest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}

			return err
		}

		// Keep the in-memory object aligned with what we just wrote.
		instance.Status = latest.Status

		return nil
	})
}

//nolint:dupl // Resource-specific writers retain the same inventory and health protocol.
func (r *namespacedResourceController) updateStatus(ctx context.Context, instance *capsulev1beta2.TenantResource, reconcileError error, checkpoint *inventoryCheckpoint) (bool, error) {
	instance.Status.UpdateStats()

	needsReconcile := false
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() (err error) {
		latest := &capsulev1beta2.TenantResource{}
		if err = r.reader.Get(ctx, types.NamespacedName{Name: instance.GetName(), Namespace: instance.GetNamespace()}, latest); err != nil {
			return err
		}

		if latest.UID != instance.UID {
			return apierrors.NewNotFound(capsulev1beta2.GroupVersion.WithResource("tenantresources").GroupResource(), instance.Name)
		}

		managed := instance.Status.ManagedResourcesStatus
		managed.ProcessedItems, needsReconcile = checkpoint.merge(latest.Status.ProcessedItems, managed.ProcessedItems)
		managed.UpdateStats()

		if latest.Generation != instance.Generation {
			// Applying an older spec can still create or prune targets. Persist that
			// inventory so the next generation can clean it up, without completing
			// its predecessor's health checks or publishing stale readiness.
			invalidateHealth := latest.Spec.HealthChecks.Enabled() && !sameHealthScanInventory(latest.Status.ProcessedItems, instance.Status.ProcessedItems)

			latest.Status.ManagedResourcesStatus = managed

			if invalidateHealth {
				invalidateHealthApplication(latest, &latest.Status.TenantResourceCommonStatus, time.Now())
			}

			if err := r.client.Status().Update(ctx, latest); err != nil {
				return err
			}

			instance.Status = latest.Status
			if len(instance.Status.ProcessedItems) > 0 {
				controllerutil.AddFinalizer(instance, meta.ControllerFinalizer)
			}

			return nil
		}

		originalStatus := latest.Status.DeepCopy()

		latest.Status = instance.Status
		latest.Status.ManagedResourcesStatus = managed
		latest.Status.ObservedGeneration = instance.GetGeneration()
		completeHealthApplication(instance, &instance.Spec.TenantResourceCommonSpec, &latest.Status.TenantResourceCommonStatus, &originalStatus.TenantResourceCommonStatus, reconcileError, time.Now())

		if needsReconcile && instance.Spec.HealthChecks.Enabled() {
			invalidateHealthApplication(instance, &latest.Status.TenantResourceCommonStatus, time.Now())
		}

		// Set Ready Condition
		readyCondition := meta.NewReadyCondition(instance)
		if reconcileError != nil {
			readyCondition.Message = reconcileError.Error()
			readyCondition.Status = metav1.ConditionFalse
			readyCondition.Reason = meta.FailedReason
		}

		if reconcileError == nil {
			if needsReconcile {
				readyCondition = meta.NewReadyConditionReconcilingReason(instance)
			} else {
				readyCondition = healthReadyCondition(instance, &instance.Spec.TenantResourceCommonSpec, &latest.Status.TenantResourceCommonStatus, readyCondition)
			}
		}

		latest.Status.Conditions.UpdateConditionByType(readyCondition)

		// Set Cordoned Condition
		cordonedCondition := meta.NewCordonedCondition(instance)

		if *instance.Spec.Cordoned {
			cordonedCondition.Reason = meta.CordonedReason
			cordonedCondition.Message = "is cordoned"
			cordonedCondition.Status = metav1.ConditionTrue
		}

		latest.Status.Conditions.UpdateConditionByType(cordonedCondition)

		if !reflect.DeepEqual(*originalStatus, latest.Status) {
			if err := r.client.Status().Update(ctx, latest); err != nil {
				return err
			}
		}

		// Keep the in-memory inventory and finalizer decision aligned even when
		// a concurrent writer has already published the merged status.
		instance.Status = latest.Status
		if len(instance.Status.ProcessedItems) > 0 {
			controllerutil.AddFinalizer(instance, meta.ControllerFinalizer)
		}

		return nil
	})

	return needsReconcile, err
}

func ForeachNamespace(
	ctx context.Context,
	controllerClient client.Client,
	resourceClient client.Client,
	collector Collector,
	opts CollectorOptions,
	log logr.Logger,
	resource capsulev1beta2.ResourceSpec,
	resourceIndex int,
	tnt capsulev1beta2.Tenant,
	acc processor.Accumulator,
) (err error) {
	namespaces, err := tenant.CollectTenantNamespaceByLabel(ctx, controllerClient, tnt, resource.NamespaceSelector)
	if err != nil {
		return err
	}

	for _, ns := range namespaces {
		if ns.DeletionTimestamp != nil {
			terminating, err := tenant.NamespaceIsPendingUnmanagedTerminationByStatus(ctx, controllerClient, &ns)
			if err != nil {
				return err
			}

			// Skip this namespace so resources are cleaned
			if terminating {
				continue
			}
		}

		opts.Iterator = NewCollectorIteratorOptions(&tnt, &ns, resource)

		objs, err := collector.CollectNamespacedItems(ctx, resourceClient, opts, resource, &ns, tnt)
		if err != nil {
			return err
		}

		i := 0

		for _, obj := range objs {
			for _, innerNs := range namespaces {
				if obj.GetNamespace() == innerNs.GetName() {
					continue
				}

				target := obj.DeepCopy()
				target.SetNamespace(innerNs.GetName())

				log.V(4).Info("adding replication for namespaced item", "name", target.GetName(), "namespace", target.GetNamespace(), "kind", target.GetKind())

				err = collector.AddToAccumulation(&tnt, &innerNs, opts, resource, target, strconv.Itoa(resourceIndex)+"/replica-"+strconv.Itoa(i), true)
				if err != nil {
					return err
				}
			}

			i++
		}

		err = collector.Collect(
			ctx,
			resourceClient,
			opts,
			&tnt,
			strconv.Itoa(resourceIndex),
			resource,
			&ns,
		)
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *namespacedResourceController) enqueueTenantResourcesForNamespaceProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	tnt, err := tenant.GetTenantByOwnerreferences(ctx, r.client, obj.GetOwnerReferences())
	if err != nil || tnt == nil {
		return nil
	}

	if !slices.ContainsFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return tenant.IsTenantOwnerReference(ref) && ref.Name == tnt.Name && ref.UID == tnt.UID
	}) {
		return nil
	}

	var requests []reconcile.Request

	resources, err := r.sources.list(ctx, r.client, sets.New(tnt.Status.Namespaces...))
	if err != nil {
		r.log.Error(err, "cannot look up tenant replications for namespace profile")

		return nil
	}

	for i := range resources {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&resources[i])})
	}

	return requests
}
