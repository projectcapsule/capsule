// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/processor"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
	"github.com/projectcapsule/capsule/pkg/tenant"
)

// Observe every status transition, including failures later hidden by a successful
// resync. Polling only the final Ready condition would miss the regression.
func observeGlobalReplication(ctx context.Context, name string) func(string) {
	watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	stream, err := watchClient.Watch(ctx, &capsulev1beta2.GlobalTenantResourceList{}, client.MatchingFields{"metadata.name": name})
	Expect(err).NotTo(HaveOccurred())
	var mu sync.Mutex
	versions := map[string]bool{}
	var failures []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event := range stream.ResultChan() {
			mu.Lock()
			if event.Type == watch.Error {
				failures = append(failures, fmt.Sprintf("watch error: %v", event.Object))
			} else if resource, ok := event.Object.(*capsulev1beta2.GlobalTenantResource); ok {
				versions[resource.ResourceVersion] = true
				for _, condition := range resource.Status.Conditions {
					if condition.Type == meta.ReadyCondition && condition.Status == metav1.ConditionFalse && condition.Reason == meta.FailedReason {
						failures = append(failures, fmt.Sprintf("%s: %s; items=%+v", resource.Name, condition.Message, resource.Status.ProcessedItems))
					}
				}
			}
			mu.Unlock()
		}
	}()
	DeferCleanup(func() { stream.Stop(); <-done })
	return func(version string) {
		Eventually(func() bool {
			mu.Lock()
			defer mu.Unlock()
			return versions[version]
		}, defaultTimeoutInterval, defaultPollInterval).Should(BeTrue(), "watch must catch up before checking intermediate conditions")
		mu.Lock()
		defer mu.Unlock()
		Expect(failures).To(BeEmpty(), "a transient conflict escaped the target retry")
	}
}

// Inject the concurrent write immediately before the real API patch, rather than
// manufacturing a Conflict error: JSON tests return a different status code.
func exerciseReplicationMetadataConflicts(namespace, excludedNamespace string, excludedOwner rbac.UserSpec) {
	ctx := context.Background()
	base := replicationConflictClient()
	conditions, err := cache.NewCELCache()
	Expect(err).NotTo(HaveOccurred())
	p := processor.Processor{GatherClient: base, Mapper: base.RESTMapper(), Conditions: conditions}
	// A created target's lifecycle owner reference requires a metadata write,
	// even when its tracking label is already part of the content SSA.
	var namespaceObject corev1.Namespace
	Expect(base.Get(ctx, client.ObjectKey{Name: namespace}, &namespaceObject)).To(Succeed())
	var parent *metav1.OwnerReference
	for _, reference := range namespaceObject.OwnerReferences {
		if tenant.IsTenantOwnerReference(reference) {
			parent = &reference
			break
		}
	}
	Expect(parent).NotTo(BeNil())
	for _, stage := range []string{"metadata", "skipped-policy", "invalid"} {
		By("checking real API responses for " + stage)
		name := "version-conflict-" + rand.String(6)
		excluded := &corev1.ConfigMap{Name: name, Namespace: excludedNamespace, Data: map[string]string{"external": "retained"}}
		actor := impersonationClient(excludedOwner.Name, withDefaultGroups([]string{excludedOwner.Name}))
		EventuallyCreation(func() error { return actor.Create(ctx, excluded) }).Should(Succeed())
		desired := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": name, "namespace": namespace},
			"data": map[string]any{"key": "retained"},
		}}
		owner := meta.ResourceFieldOwner("e2e-" + name)
		policy := &apiruntime.ResourceReplicationPolicy{Protect: new(false)}
		if stage == "skipped-policy" {
			_, err := p.Apply(ctx, base, desired, owner, false, false, parent, nil, policy)
			Expect(err).NotTo(HaveOccurred())
			policy.Condition, policy.Protect = "false", new(true)
			Expect(unstructured.SetNestedField(desired.Object, "must-not-apply", "data", "key")).To(Succeed())
		}
		patches, reads := 0, 0
		racing := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				reads++
				return c.Get(ctx, key, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				manager := (&client.PatchOptions{}).ApplyOptions(opts).FieldManager
				if patch.Type() != types.JSONPatchType || manager != meta.ResourceControllerFieldOwnerPrefix() {
					return c.Patch(ctx, obj, patch, opts...)
				}
				patches++
				if stage == "invalid" {
					err := c.Patch(ctx, obj, client.RawPatch(types.JSONPatchType, []byte(`[{"op":"add","path":"/metadata/labels/invalid key","value":"value"}]`)), opts...)
					Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an actual API validation error: %v", err)
					return err
				}
				if patches == 1 {
					Eventually(func() error {
						current := &corev1.ConfigMap{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
							return err
						}
						if current.Annotations == nil {
							current.Annotations = map[string]string{}
						}
						current.Annotations["external.example/concurrent"] = "retained"
						return c.Update(ctx, current)
					}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
					err := c.Patch(ctx, obj, patch, opts...)
					Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected HTTP 409 from a real stale patch: %v", err)
					return err
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		result, err := p.Apply(ctx, racing, desired, owner, false, false, parent, nil, policy)
		if stage == "invalid" {
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
			Expect(patches).To(Equal(1), "genuine validation failures must not be retried")
			Expect(reads).To(Equal(1))
		} else {
			Expect(err).NotTo(HaveOccurred())
			Expect(patches).To(Equal(2))
			Expect(reads).To(Equal(2), "each retry must read fresh state without extra lookups")
			Expect(result.Skipped).To(Equal(stage == "skipped-policy"))
		}
		actual := &corev1.ConfigMap{}
		Expect(base.Get(ctx, client.ObjectKeyFromObject(desired), actual)).To(Succeed())
		Expect(result.UID).To(Equal(actual.UID))
		Expect(result.LastApply).NotTo(BeNil())
		Expect(actual.Data).To(Equal(map[string]string{"key": "retained"}))
		Expect(actual.Labels).NotTo(HaveKey("invalid key"))
		if stage != "invalid" {
			Expect(actual.Annotations).To(HaveKeyWithValue("external.example/concurrent", "retained"))
		}
		expectConfigMapData(excludedNamespace, name, map[string]string{"external": "retained"})
	}
}

func exerciseReplicationFailedApply(tenant, namespace, excludedNamespace string, owner, excludedOwner rbac.UserSpec, failure string) {
	ctx := context.Background()
	base := replicationConflictClient()
	conditions, err := cache.NewCELCache()
	Expect(err).NotTo(HaveOccurred())
	p := processor.Processor{GatherClient: base, Mapper: base.RESTMapper(), Conditions: conditions}
	for _, deletion := range []apiruntime.ResourceDeletionPolicy{apiruntime.ResourceDeletionPolicyRemove, apiruntime.ResourceDeletionPolicyOrphan} {
		name := "failed-apply-" + rand.String(6)
		excludedActor := impersonationClient(excludedOwner.Name, withDefaultGroups([]string{excludedOwner.Name}))
		excluded := &corev1.ConfigMap{Name: name, Namespace: excludedNamespace, Data: map[string]string{"external": "retained"}}
		EventuallyCreation(func() error { return excludedActor.Create(ctx, excluded) }).Should(Succeed())
		desired := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": name, "namespace": namespace},
			"data": map[string]any{"key": "retained"},
		}}
		attempts, failedReads := 0, 0
		failRead := false
		racing := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failRead && key.Name == name && key.Namespace == namespace {
					failedReads++
					return apierrors.NewServiceUnavailable("e2e target read unavailable")
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if patch.Type() != types.ApplyPatchType {
					return c.Patch(ctx, obj, patch, opts...)
				}
				attempts++
				Eventually(func() error {
					current := &corev1.ConfigMap{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
						return err
					}
					if current.Annotations == nil {
						current.Annotations = map[string]string{}
					}
					current.Annotations["external.example/attempt"] = fmt.Sprint(attempts)
					return c.Update(ctx, current)
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
				err := c.Patch(ctx, obj, patch, opts...)
				Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected a real SSA version conflict: %v", err)
				failRead = failure != "exhausted"
				return err
			},
		})
		id := gvk.NewResourceID(desired, tenant, "0/raw-0")
		policy := &apiruntime.ResourceReplicationPolicy{Protect: new(false), Deletion: deletion}
		if failure == "conditional-read" {
			policy.Condition = "true"
		}
		acc := processor.Accumulator{}
		processor.AccumulatorAdd(acc, id, processor.AccumulatorObject{Object: desired, Policy: policy})
		processed := meta.ProcessedItems{}
		opts := processor.ProcessorOptions{FieldOwnerPrefix: meta.ResourceFieldOwner(name), Prune: true}
		Expect(p.Reconcile(ctx, logr.Discard(), racing, &processed, acc, opts)).To(MatchError(ContainSubstring("applying of 1 resources failed")))
		if failure == "exhausted" {
			Expect(attempts).To(Equal(retry.DefaultBackoff.Steps))
		} else {
			Expect(attempts).To(Equal(1))
			Expect(failedReads).To(Equal(1))
		}
		Expect(processed).To(HaveLen(1))
		Expect(processed[0].Status).To(Equal(metav1.ConditionFalse))
		if failure == "exhausted" {
			Expect(processed[0].Message).To(ContainSubstring("the object has been modified"))
		} else {
			Expect(processed[0].Message).To(ContainSubstring("e2e target read unavailable"))
		}
		Expect(processed[0].Created).To(BeTrue())
		Expect(processed[0].Policy.Deletion).To(Equal(deletion))
		actual := &corev1.ConfigMap{}
		Expect(base.Get(ctx, client.ObjectKeyFromObject(desired), actual)).To(Succeed())
		Expect(processed[0].LastApply.Equal(&actual.CreationTimestamp)).To(BeTrue(), "creation must remain tracked after the apply fails")
		By("removing the failed item before any successful resync")
		Expect(p.Reconcile(ctx, logr.Discard(), base, &processed, processor.Accumulator{}, opts)).To(Succeed())
		Expect(processed).To(BeEmpty())
		if deletion == apiruntime.ResourceDeletionPolicyRemove {
			Expect(apierrors.IsNotFound(base.Get(ctx, client.ObjectKeyFromObject(desired), actual))).To(BeTrue())
		} else {
			Expect(base.Get(ctx, client.ObjectKeyFromObject(desired), actual)).To(Succeed())
			Expect(actual.Data).To(Equal(map[string]string{"key": "retained"}))
			actor := impersonationClient(owner.Name, withDefaultGroups([]string{owner.Name}))
			Eventually(func() error {
				if err := actor.Get(ctx, client.ObjectKeyFromObject(desired), actual); err != nil {
					return err
				}
				return actor.Patch(ctx, actual, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"owner":"allowed"}}}`)))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Expect(base.Get(ctx, client.ObjectKeyFromObject(desired), actual)).To(Succeed())
			Expect(actual.Annotations).To(HaveKeyWithValue("owner", "allowed"))
		}
		expectConfigMapData(excludedNamespace, name, map[string]string{"external": "retained"})
	}
}

// Replication writes use the controller identity, which is authorized to create
// lifecycle markers. Keep ordinary tenant-owner clients for tenant operations.
func replicationConflictClient() client.WithWatch {
	controllerConfig := rest.CopyConfig(cfg)
	controllerConfig.Impersonate = rest.ImpersonationConfig{UserName: ControllerServiceAccountFull, Groups: serviceAccountGroups(ControllerNamespace)}
	c, err := client.NewWithWatch(controllerConfig, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	return c
}

// Create the target from a second writer immediately before our create, so the
// real API returns AlreadyExists. Capsule targets must be adopted through the
// retry; foreign ones must still fail the adoption check untouched.
func exerciseReplicationCreateRace(namespace string) {
	ctx := context.Background()
	base := replicationConflictClient()
	conditions, err := cache.NewCELCache()
	Expect(err).NotTo(HaveOccurred())
	p := processor.Processor{GatherClient: base, Mapper: base.RESTMapper(), Conditions: conditions}
	capsuleLabels := map[string]string{meta.CreatedByCapsuleLabel: meta.ValueControllerReplications}
	for _, tc := range []struct {
		name string
		// racer: labels and data written by the racing create; owner "" means our
		// field owner, "other" a different GTR owner, "none" no field owner.
		labels     map[string]string
		data       map[string]string
		racerOwner string
		annotate   bool
		wantErr    string
		wantConfl  bool
		wantData   map[string]string
	}{
		{name: "same owner, racer field dropped by desired", labels: capsuleLabels, data: map[string]string{"key": "stale", "dropped": "x"}, wantData: map[string]string{"key": "desired"}},
		{name: "different GTR owner, Force=false conflicts and keeps racer values", labels: capsuleLabels, data: map[string]string{"key": "stale"}, racerOwner: "other", wantConfl: true, wantData: map[string]string{"key": "stale"}},
		{name: "non-Capsule annotation survives", labels: capsuleLabels, data: map[string]string{"key": "stale"}, annotate: true, wantData: map[string]string{"key": "desired"}},
		{name: "foreign unlabelled target is rejected untouched", data: map[string]string{"key": "stale"}, racerOwner: "none", wantErr: "cannot be adopted", wantData: map[string]string{"key": "stale"}},
	} {
		By("racing a target create: " + tc.name)
		name := "create-race-" + rand.String(6)
		desired := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": name, "namespace": namespace},
			"data": map[string]any{"key": "desired"},
		}}
		owner := meta.ResourceFieldOwner("e2e-" + name)
		creates, applies := 0, 0
		racing := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if patch.Type() == types.ApplyPatchType {
					applies++
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				creates++
				if creates == 1 {
					racer := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: tc.labels}, Data: tc.data}
					var racerOpts []client.CreateOption
					switch tc.racerOwner {
					case "":
						racerOpts = opts // A racing reconcile writes with our field owner.
					case "other":
						racerOpts = []client.CreateOption{client.FieldOwner(meta.ResourceFieldOwner("e2e-other-" + name))}
					}
					Expect(c.Create(ctx, racer, racerOpts...)).To(Succeed())
					if tc.annotate {
						patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"other/note":"kept"}}}`))
						Expect(c.Patch(ctx, racer, patch, client.FieldOwner("kubectl-edit"))).To(Succeed())
					}
				}
				err := c.Create(ctx, obj, opts...)
				if creates == 1 {
					Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "expected a real AlreadyExists: %v", err)
				}
				return err
			},
		})
		result, err := p.Apply(ctx, racing, desired, owner, false, false, nil, nil, &apiruntime.ResourceReplicationPolicy{Protect: new(false)})
		Expect(creates).To(Equal(1), "the retry must take the update path, not create again")
		actual := &corev1.ConfigMap{}
		Expect(base.Get(ctx, client.ObjectKeyFromObject(desired), actual)).To(Succeed())
		for _, mf := range actual.ManagedFields {
			fields := ""
			if mf.FieldsV1 != nil {
				fields = string(mf.FieldsV1.Raw)
			}
			line := fmt.Sprintf("[%s] managedFields manager=%s op=%s fields=%s", tc.name, mf.Manager, mf.Operation, fields)
			GinkgoWriter.Println(line)
			AddReportEntry("managedFields: "+tc.name, line)
		}
		switch {
		case tc.wantErr != "":
			Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
			Expect(actual.Labels).NotTo(HaveKey(meta.CreatedByCapsuleLabel))
			Expect(applies).To(BeZero(), "a rejected adoption must not reach apply")
		case tc.wantConfl:
			Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected a field-manager conflict: %v", err)
			Expect(apierrors.HasStatusCause(err, metav1.CauseTypeFieldManagerConflict)).To(BeTrue(), "expected cause FieldManagerConflict: %v", err)
			Expect(applies).To(Equal(1), "a field-manager conflict must not be retried")
		default:
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Created).To(BeTrue())
			Expect(result.UID).To(Equal(actual.UID))
			Expect(applies).To(Equal(1), "convergence takes exactly one apply")
			Expect(actual.Labels).To(HaveKeyWithValue(meta.CreatedByCapsuleLabel, meta.ValueControllerReplications))
		}
		Expect(actual.Data).To(Equal(tc.wantData))
		if tc.annotate {
			Expect(actual.Annotations).To(HaveKeyWithValue("other/note", "kept"))
		}
		Expect(base.Delete(ctx, actual)).To(Succeed())
	}
}
