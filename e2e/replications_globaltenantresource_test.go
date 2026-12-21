// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	apimeta "github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
	"github.com/projectcapsule/capsule/pkg/template"
)

const (
	managedByLabel = "projectcapsule.dev/managed-by"
	createdByLabel = "projectcapsule.dev/created-by"
	resourcesLabel = "resources"
)

var _ = Describe("GlobalTenantResource", Label("replications", "global", "globaltenantresource"), func() {
	var (
		ctx context.Context

		// prefix is unique per spec. Tenants, namespaces, owners, source
		// namespaces and the tenant-selector label values all derive from it, so
		// the specs of this container can run concurrently on different Ginkgo
		// processes without selecting or cleaning up each other's objects.
		prefix  string
		energyA string
		energyB string

		tenantA *capsulev1beta2.Tenant
		tenantB *capsulev1beta2.Tenant

		tenantAOwner rbac.UserSpec
		tenantBOwner rbac.UserSpec

		tenantANamespaces []string
		tenantBNamespaces []string
		allNamespaces     []string
	)

	// tenantASelector matches only this spec's tenant A.
	tenantASelector := func() metav1.LabelSelector {
		return metav1.LabelSelector{MatchLabels: map[string]string{"energy": energyA}}
	}

	// createGlobalTenantResource stamps the per-spec run label on the object so
	// that AfterEach removes exactly the GlobalTenantResources of this spec.
	createGlobalTenantResource := func(gtr *capsulev1beta2.GlobalTenantResource) {
		if gtr.Labels == nil {
			gtr.Labels = map[string]string{}
		}

		gtr.Labels[e2eRunLabel] = prefix

		EventuallyCreation(func() error { return k8sClient.Create(ctx, gtr) }).Should(Succeed())
	}

	It("converts legacy settings and applies independent resource policies across tenant boundaries", Label("replication-policy"), func() {
		exerciseReplicationPolicies(ptr.To(tenantASelector()), tenantA.Name, "", tenantANamespaces[0], tenantBNamespaces[0], tenantAOwner)
	})

	It("preserves explicit policies after a partial first apply", Label("policy-metadata-failure", "policy-first-apply-failure"), func() {
		exerciseInitialReplicationPolicyFailure(ptr.To(tenantASelector()), tenantA.Name, "", tenantANamespaces[0], tenantBNamespaces[0], tenantAOwner)
	})

	It("retains effective policy when protection metadata reconciliation fails", Label("policy-metadata-failure"), func() {
		exerciseReplicationPolicyFailure(ptr.To(tenantASelector()), tenantA.Name, "", tenantANamespaces[0], tenantBNamespaces[0], tenantAOwner)
	})

	It("keeps a shared adopted target protected until its last owner departs", Label("shared-protection", "protection-markers"), func() {
		exerciseSharedReplicationProtection(ptr.To(tenantASelector()), tenantA.Name, "", tenantANamespaces[0], tenantBNamespaces[0], tenantAOwner, false)
	})

	It("keeps shared protection when one parent switches to Orphan", Label("shared-orphan-protection"), func() {
		exerciseSharedReplicationProtection(ptr.To(tenantASelector()), tenantA.Name, "", tenantANamespaces[0], tenantBNamespaces[0], tenantAOwner, true)
	})

	It("completes first and updated applies despite native status writers", Label("replication-conflicts"), func() {
		profileLabel := "e2e.projectcapsule.dev/conflict-profile"
		for _, name := range []string{tenantANamespaces[0], tenantBNamespaces[0]} {
			Eventually(func() error {
				ns := &corev1.Namespace{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, ns); err != nil {
					return err
				}
				ns.Labels[profileLabel] = prefix
				return k8sClient.Update(ctx, ns)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
		gtr := &capsulev1beta2.GlobalTenantResource{Name: prefix + "-conflicts", Spec: capsulev1beta2.GlobalTenantResourceSpec{
			TenantSelector: tenantASelector(), Scope: api.ResourceScopeNamespace,
			TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{ResyncPeriod: metav1.Duration{Duration: time.Hour}, Resources: []capsulev1beta2.ResourceSpec{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{profileLabel: prefix}}}}},
		}}
		for i := range 8 {
			name := fmt.Sprintf("conflict-%d", i)
			// The Deployment controller immediately writes status after creation
			// and spec updates, racing the GTR's resource-version precondition.
			target := appsv1.Deployment{APIVersion: "apps/v1", Kind: "Deployment", Name: name, Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](0), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"test": name}}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"test": name}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.10.1"}}}}}}
			raw, err := json.Marshal(target)
			Expect(err).NotTo(HaveOccurred())
			gtr.Spec.Resources[0].RawItems = append(gtr.Spec.Resources[0].RawItems, capsulev1beta2.RawExtension{Raw: raw})
		}
		assertNoFailure := observeGlobalReplication(ctx, gtr.Name)
		createGlobalTenantResource(gtr)
		check := func(revision string) {
			latest := &capsulev1beta2.GlobalTenantResource{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gtr), latest)).To(Succeed())
				g.Expect(latest.Status.ObservedGeneration).To(Equal(latest.Generation))
				ready := latest.Status.Conditions.GetConditionByType(meta.ReadyCondition)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(latest.Status.ProcessedItems).To(HaveLen(8))
				for i := range 8 {
					target := &appsv1.Deployment{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: fmt.Sprintf("conflict-%d", i)}, target)).To(Succeed())
					g.Expect(target.Spec.Template.Annotations["revision"]).To(Equal(revision))
				}
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			assertNoFailure(latest.ResourceVersion)
		}
		check("")
		Eventually(func() error {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(gtr), latest); err != nil {
				return err
			}
			for i := range latest.Spec.Resources[0].RawItems {
				target := appsv1.Deployment{}
				if err := json.Unmarshal(latest.Spec.Resources[0].RawItems[i].Raw, &target); err != nil {
					return err
				}
				target.Spec.Template.Annotations = map[string]string{"revision": "updated"}
				raw, err := json.Marshal(target)
				if err != nil {
					return err
				}
				latest.Spec.Resources[0].RawItems[i].Raw = raw
			}
			return k8sClient.Update(ctx, latest)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		check("updated")
		for _, ns := range []string{tenantANamespaces[1], tenantBNamespaces[0]} {
			for i := range 8 {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: fmt.Sprintf("conflict-%d", i)}, &appsv1.Deployment{})
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "replication escaped its namespace/tenant selection: %v", err)
			}
		}
	})

	It("retries stale metadata versions while preserving validation failures", Label("replication-conflicts", "replication-conflict-review"), func() {
		TenantNamespaceReady(tenantA, &corev1.Namespace{Name: tenantANamespaces[0]}, uint(len(tenantANamespaces)))
		TenantNamespaceReady(tenantB, &corev1.Namespace{Name: tenantBNamespaces[0]}, uint(len(tenantBNamespaces)))
		exerciseReplicationMetadataConflicts(tenantANamespaces[0], tenantBNamespaces[0], tenantBOwner)
	})

	It("adopts a Capsule target created by a racing reconcile", Label("replication-conflicts", "replication-create-race"), func() {
		TenantNamespaceReady(tenantA, &corev1.Namespace{Name: tenantANamespaces[0]}, uint(len(tenantANamespaces)))
		exerciseReplicationCreateRace(tenantANamespaces[0])
	})

	It("cleans up partial creation after exhausting apply conflicts", Label("replication-conflicts", "replication-conflict-review"), func() {
		TenantNamespaceReady(tenantA, &corev1.Namespace{Name: tenantANamespaces[0]}, uint(len(tenantANamespaces)))
		TenantNamespaceReady(tenantB, &corev1.Namespace{Name: tenantBNamespaces[0]}, uint(len(tenantBNamespaces)))
		exerciseReplicationFailedApply(tenantA.Name, tenantANamespaces[0], tenantBNamespaces[0], tenantAOwner, tenantBOwner, "exhausted")
	})

	It("migrates legacy generator origins across reordering, pruning, and scoped reconciliation while preserving UIDs and tenant isolation", Label("generator-origin-migration"), func() {
		TenantNamespaceReady(tenantA, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantANamespaces[0]}}, uint(len(tenantANamespaces)))
		TenantNamespaceReady(tenantA, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantANamespaces[1]}}, uint(len(tenantANamespaces)))
		TenantNamespaceReady(tenantB, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantBNamespaces[0]}}, uint(len(tenantBNamespaces)))

		saNamespace := tenantANamespaces[2]
		TenantNamespaceReady(tenantA, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: saNamespace}}, uint(len(tenantANamespaces)))
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-gen-runner", Namespace: saNamespace}}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())
		genRoleName := prefix + "-gen-role"
		genRBName := prefix + "-gen-rb"
		genRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name:   genRoleName,
				Labels: map[string]string{"e2e.capsule.dev/generator-migration-spec": prefix},
			},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{""},
				Resources: []string{"configmaps", "namespaces"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			}},
		}
		genRB := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:   genRBName,
				Labels: map[string]string{"e2e.capsule.dev/generator-migration-spec": prefix},
			},
			Subjects: []rbacv1.Subject{{
				Kind:      "ServiceAccount",
				Name:      sa.Name,
				Namespace: saNamespace,
			}},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     genRoleName,
			},
		}
		Expect(k8sClient.Create(ctx, genRole)).To(Succeed())
		Expect(k8sClient.Create(ctx, genRB)).To(Succeed())
		DeferCleanup(func() {
			cleanupGlobalTenantResources(ctx, client.MatchingLabels{e2eRunLabel: prefix})
			ignoreNotFound(k8sClient.Delete(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: genRBName}}))
			ignoreNotFound(k8sClient.Delete(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: genRoleName}}))
		})

		srcLabel := "e2e.projectcapsule.dev/gen-src"
		for _, item := range []struct {
			name string
			val  string
		}{
			{name: "alpha", val: "v-alpha"},
			{name: "beta", val: "v-beta"},
			{name: "gamma", val: "v-gamma"},
		} {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      prefix + "-" + item.name,
					Namespace: saNamespace,
					Labels:    map[string]string{srcLabel: prefix},
				},
				Data: map[string]string{"target": item.name, "val": item.val},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		}

		targetNsLabel := "e2e.projectcapsule.dev/gen-target"
		Eventually(func() error {
			ns := &corev1.Namespace{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: tenantANamespaces[0]}, ns); err != nil {
				return err
			}
			ns.Labels[targetNsLabel] = prefix
			return k8sClient.Update(ctx, ns)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		gtr := &capsulev1beta2.GlobalTenantResource{
			ObjectMeta: metav1.ObjectMeta{Name: prefix + "-gen-migrate"},
			Spec: capsulev1beta2.GlobalTenantResourceSpec{
				TenantSelector: tenantASelector(),
				Scope:          api.ResourceScopeNamespace,
				ServiceAccount: &meta.NamespacedRFC1123ObjectReferenceWithNamespace{
					Name:      meta.RFC1123Name(sa.Name),
					Namespace: meta.RFC1123SubdomainName(sa.Namespace),
				},
				TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
					ResyncPeriod:    metav1.Duration{Duration: time.Hour},
					PruningOnDelete: ptr.To(true),
					Resources: []capsulev1beta2.ResourceSpec{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{targetNsLabel: prefix}},
						Policy: &apiruntime.ResourceReplicationPolicy{
							Creation: apiruntime.ResourceCreationPolicyOwner,
							Deletion: apiruntime.ResourceDeletionPolicyRemove,
							Protect:  ptr.To(true),
						},
						Context: &template.TemplateContext{
							Resources: []*template.TemplateResourceReference{{
								ResourceReference: template.ResourceReference{
									VersionKind: apiruntime.VersionKind{
										APIVersion: "v1",
										Kind:       "ConfigMap",
									},
									Namespace: saNamespace,
									Selector:  &metav1.LabelSelector{MatchLabels: map[string]string{srcLabel: prefix}},
								},
								Index: "inputs",
							}},
						},
						Generators: []capsulev1beta2.TemplateItemSpec{{
							MissingKey: "zero",
							Template: `{{ range $item := $.inputs }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: out-{{ index $item.data "target" }}
data:
  val: {{ index $item.data "val" }}
{{ end }}
`,
						}},
					}},
				},
			},
		}
		createGlobalTenantResource(gtr)

		var betaUID, gammaUID types.UID
		Eventually(func(g Gomega) {
			latest := &capsulev1beta2.GlobalTenantResource{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gtr), latest)).To(Succeed())
			g.Expect(latest.Status.ObservedGeneration).To(Equal(latest.GetGeneration()))
			g.Expect(latest.Status.ProcessedItems).To(HaveLen(3))
			for _, item := range latest.Status.ProcessedItems {
				g.Expect(item.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(item.LastApply.IsZero()).To(BeFalse())
			}

			alpha := &corev1.ConfigMap{}
			beta := &corev1.ConfigMap{}
			gamma := &corev1.ConfigMap{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: "out-alpha"}, alpha)).To(Succeed())
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: "out-beta"}, beta)).To(Succeed())
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: "out-gamma"}, gamma)).To(Succeed())
			betaUID = beta.UID
			gammaUID = gamma.UID
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		var cordonedGen int64
		Eventually(func() error {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(gtr), latest); err != nil {
				return err
			}
			latest.Spec.Cordoned = ptr.To(true)
			if err := k8sClient.Update(ctx, latest); err != nil {
				return err
			}
			cordonedGen = latest.GetGeneration()
			return nil
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		Eventually(func(g Gomega) {
			latest := &capsulev1beta2.GlobalTenantResource{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gtr), latest)).To(Succeed())
			g.Expect(latest.Status.ObservedGeneration).To(Equal(cordonedGen))
			g.Expect(latest.Status.ProcessedItems).To(HaveLen(3))
			cond := latest.Status.Conditions.GetConditionByType(meta.CordonedCondition)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		ownerPrefix := meta.ReplicationFieldOwnerPrefix(gtr.Name, "") + "/"
		controllerClient := impersonationClient(ControllerServiceAccountFull, nil)
		makeE2EResID := func(ns, name, tenant, origin string) *gvk.ResourceID {
			return &gvk.ResourceID{
				TenantResourceIDWithOrigin: gvk.TenantResourceIDWithOrigin{
					TenantResourceID: gvk.TenantResourceID{Tenant: tenant},
					Origin:           origin,
				},
				Version:   "v1",
				Kind:      "ConfigMap",
				Namespace: ns,
				Name:      name,
			}
		}
		for idx, targetName := range []string{"out-alpha", "out-beta", "out-gamma"} {
			legacyOrigin := fmt.Sprintf("0/generator-0-%d", idx)
			newOrigin := "0/generator-0-0"
			if idx > 0 {
				Eventually(func(g Gomega) {
					cm := &corev1.ConfigMap{}
					g.Expect(controllerClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: targetName}, cm)).To(Succeed())
					oldMgr := ownerPrefix + makeE2EResID(tenantANamespaces[0], targetName, tenantA.Name, newOrigin).FieldOwner("")
					legacyMgr := ownerPrefix + makeE2EResID(tenantANamespaces[0], targetName, tenantA.Name, legacyOrigin).FieldOwner("")
					fields := cm.GetManagedFields()
					matched := false
					for i := range fields {
						if fields[i].Manager == oldMgr {
							fields[i].Manager = legacyMgr
							matched = true
						} else if fields[i].Manager == legacyMgr {
							matched = true
						}
					}
					g.Expect(matched).To(BeTrue(), "expected replication field manager on %s", targetName)
					raw, err := json.Marshal([]map[string]any{
						{"op": "replace", "path": "/metadata/resourceVersion", "value": cm.ResourceVersion},
						{"op": "replace", "path": "/metadata/managedFields", "value": fields},
					})
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(controllerClient.Patch(ctx, cm, client.RawPatch(types.JSONPatchType, raw))).To(Succeed())
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
		}

		Eventually(func(g Gomega) {
			latest := &capsulev1beta2.GlobalTenantResource{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gtr), latest)).To(Succeed())
			g.Expect(latest.Status.ProcessedItems).To(HaveLen(3))
			foundBeta, foundGamma := false, false
			for i := range latest.Status.ProcessedItems {
				switch latest.Status.ProcessedItems[i].Name {
				case "out-beta":
					latest.Status.ProcessedItems[i].Origin = "0/generator-0-1"
					foundBeta = true
				case "out-gamma":
					latest.Status.ProcessedItems[i].Origin = "0/generator-0-2"
					foundGamma = true
				}
			}
			g.Expect(foundBeta && foundGamma).To(BeTrue())
			g.Expect(k8sClient.Status().Update(ctx, latest)).To(Succeed())
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		// Verify seeded legacy origins and live field managers remain persisted before uncordoning.
		verifyLatest := &capsulev1beta2.GlobalTenantResource{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gtr), verifyLatest)).To(Succeed())
		seededOrigins := make(map[string]string, len(verifyLatest.Status.ProcessedItems))
		for _, item := range verifyLatest.Status.ProcessedItems {
			seededOrigins[item.Name] = item.Origin
		}
		Expect(seededOrigins["out-beta"]).To(Equal("0/generator-0-1"))
		Expect(seededOrigins["out-gamma"]).To(Equal("0/generator-0-2"))

		for idx, targetName := range []string{"out-beta", "out-gamma"} {
			legacyOrigin := fmt.Sprintf("0/generator-0-%d", idx+1)
			wantMgr := ownerPrefix + makeE2EResID(tenantANamespaces[0], targetName, tenantA.Name, legacyOrigin).FieldOwner("")
			cm := &corev1.ConfigMap{}
			Expect(controllerClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: targetName}, cm)).To(Succeed())
			var mgrs []string
			for _, mf := range cm.GetManagedFields() {
				mgrs = append(mgrs, mf.Manager)
			}
			Expect(mgrs).To(ContainElement(wantMgr))
		}

		Expect(k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-alpha", Namespace: saNamespace}})).To(Succeed())
		Eventually(func() error {
			betaSrc := &corev1.ConfigMap{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: saNamespace, Name: prefix + "-beta"}, betaSrc); err != nil {
				return err
			}
			betaSrc.Data["val"] = "v-beta-updated"
			return k8sClient.Update(ctx, betaSrc)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		Eventually(func() error {
			latest := &capsulev1beta2.GlobalTenantResource{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(gtr), latest); err != nil {
				return err
			}
			latest.Spec.Cordoned = ptr.To(false)
			return k8sClient.Update(ctx, latest)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		expectConfigMapDeleted(tenantANamespaces[0], "out-alpha")
		Eventually(func(g Gomega) {
			beta := &corev1.ConfigMap{}
			gamma := &corev1.ConfigMap{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: "out-beta"}, beta)).To(Succeed())
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: "out-gamma"}, gamma)).To(Succeed())
			g.Expect(beta.UID).To(Equal(betaUID))
			g.Expect(gamma.UID).To(Equal(gammaUID))
			g.Expect(beta.Data["val"]).To(Equal("v-beta-updated"))
			g.Expect(gamma.Data["val"]).To(Equal("v-gamma"))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		actorA := impersonationClient(tenantAOwner.Name, withDefaultGroups([]string{tenantAOwner.Name}))
		Expect(actorA.Patch(
			ctx,
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: tenantANamespaces[0], Name: "out-beta"}},
			client.RawPatch(types.MergePatchType, []byte(`{"data":{"val":"tamper"}}`)),
		)).To(MatchError(Or(
			ContainSubstring("is managed by a global capsule replication "+gtr.Name),
			ContainSubstring("protected by a capsule replication"),
		)))
		freshBeta := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[0], Name: "out-beta"}, freshBeta)).To(Succeed())
		Expect(freshBeta.Data["val"]).To(Equal("v-beta-updated"))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantBNamespaces[0], Name: "out-beta"}, &corev1.ConfigMap{}))).To(BeTrue())

		Eventually(func() error {
			ns := &corev1.Namespace{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: tenantANamespaces[1]}, ns); err != nil {
				return err
			}
			ns.Labels[targetNsLabel] = prefix
			return k8sClient.Update(ctx, ns)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			scopedBeta := &corev1.ConfigMap{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[1], Name: "out-beta"}, scopedBeta)).To(Succeed())
			g.Expect(scopedBeta.Data["val"]).To(Equal("v-beta-updated"))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	})

	It("keeps cleanup state when a conflict retry cannot read its target", Label("replication-conflicts", "replication-conflict-review", "replication-observation-failure"), func() {
		TenantNamespaceReady(tenantA, &corev1.Namespace{Name: tenantANamespaces[0]}, uint(len(tenantANamespaces)))
		TenantNamespaceReady(tenantB, &corev1.Namespace{Name: tenantBNamespaces[0]}, uint(len(tenantBNamespaces)))
		for _, failure := range []string{"read", "conditional-read"} {
			exerciseReplicationFailedApply(tenantA.Name, tenantANamespaces[0], tenantBNamespaces[0], tenantAOwner, tenantBOwner, failure)
		}
	})

	BeforeEach(func() {
		ctx = context.Background()

		prefix = "e2e-gtr-" + rand.String(6)
		energyA = "solar-" + prefix
		energyB = "lunar-" + prefix

		tenantAOwner = rbac.UserSpec{Name: prefix + "-owner-a", Kind: rbac.OwnerKind("User")}
		tenantBOwner = rbac.UserSpec{Name: prefix + "-owner-b", Kind: rbac.OwnerKind("User")}

		tenantANamespaces = []string{prefix + "-a-one", prefix + "-a-two", prefix + "-a-system"}
		tenantBNamespaces = []string{prefix + "-b-one", prefix + "-b-two"}
		allNamespaces = append(append([]string{}, tenantANamespaces...), tenantBNamespaces...)

		tenantA = &capsulev1beta2.Tenant{
			Name: prefix + "-a",
			Labels: map[string]string{
				"energy": energyA,
				"group":  "alpha",
				"env":    "e2e",
			},
			Spec: capsulev1beta2.TenantSpec{
				Owners: rbac.OwnerListSpec{{
					UserSpec: tenantAOwner,
				}},
				AdditionalRoleBindings: []rbac.AdditionalRoleBindingsSpec{{
					ClusterRoleName: "admin",
					Subjects: []rbacv1.Subject{{
						Kind: "User",
						Name: "bob",
					}},
				}},
			},
		}

		tenantB = &capsulev1beta2.Tenant{
			Name: prefix + "-b",
			Labels: map[string]string{
				"energy": energyB,
				"group":  "beta",
				"env":    "e2e",
			},
			Spec: capsulev1beta2.TenantSpec{
				Owners: rbac.OwnerListSpec{{
					UserSpec: tenantBOwner,
				}},
			},
		}

		EventuallyCreation(func() error {
			tenantA.ResourceVersion = ""
			return k8sClient.Create(ctx, tenantA)
		}).Should(Succeed())
		TenantReady(tenantA, metav1.ConditionTrue, defaultTimeoutInterval)

		EventuallyCreation(func() error {
			tenantB.ResourceVersion = ""
			return k8sClient.Create(ctx, tenantB)
		}).Should(Succeed())
		TenantReady(tenantB, metav1.ConditionTrue, defaultTimeoutInterval)

		for _, ns := range tenantANamespaces {
			namespace := NewNamespace(ns, map[string]string{
				apimeta.TenantLabel: tenantA.GetName(),
			})
			NamespaceCreation(namespace, tenantAOwner, defaultTimeoutInterval).Should(Succeed())
		}

		for _, ns := range tenantBNamespaces {
			namespace := NewNamespace(ns, map[string]string{
				apimeta.TenantLabel: tenantB.GetName(),
			})
			NamespaceCreation(namespace, tenantBOwner, defaultTimeoutInterval).Should(Succeed())
		}
	})

	AfterEach(func() {
		cleanupGlobalTenantResources(ctx, client.MatchingLabels{e2eRunLabel: prefix})

		// The names are unique per spec, so nothing waits for the namespaces or
		// the Tenants to be gone (see DeleteNamespaceInBackground).
		for _, ns := range allNamespaces {
			DeleteNamespaceInBackground(ctx, ns)
		}

		DeleteInBackground(tenantA)
		DeleteInBackground(tenantB)
	})

	// These specs share the controller's cluster-scoped RBAC fixture and sweep
	// the ClusterRoles they replicate by label, so they stay serialised on one
	// process (Ordered) while the rest of the container runs in parallel.
	Context("cluster-scoped objects", Ordered, func() {
		const (
			controllerClusterResourceRoleName    = "gtr-controller-cluster-resource-writer"
			controllerClusterResourceBindingName = "gtr-controller-cluster-resource-writer-binding"
		)

		BeforeEach(func() {
			bindServiceAccountToClusterResources(
				ControllerNamespace,
				ControllerServiceAccount,
				controllerClusterResourceRoleName,
				controllerClusterResourceBindingName,
				[]rbacv1.PolicyRule{
					{
						APIGroups: []string{rbacv1.GroupName},
						Resources: []string{"clusterroles"},
						Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
					},
					{
						APIGroups: []string{""},
						Resources: []string{"configmaps"},
						Verbs:     []string{"get", "list"},
					},
					{
						APIGroups: []string{""},
						Resources: []string{"secrets"},
						Verbs:     []string{"get"},
					},
				},
			)
		})

		AfterEach(func() {
			// Delete this spec's GlobalTenantResources while the controller still
			// holds the cluster-scoped permissions it needs to prune, then sweep
			// whatever ClusterRole pruning left behind.
			cleanupGlobalTenantResources(ctx, client.MatchingLabels{e2eRunLabel: prefix})

			Eventually(func() error {
				clusterRoleList := &rbacv1.ClusterRoleList{}
				labelSelector := client.MatchingLabels{"e2e.capsule.dev/test-suite": "true"}
				if err := k8sClient.List(context.TODO(), clusterRoleList, labelSelector); err != nil {
					return err
				}

				for _, clusterRole := range clusterRoleList.Items {
					if err := k8sClient.Delete(context.TODO(), &clusterRole); err != nil {
						return err
					}
				}

				return nil
			}, "30s", "5s").Should(Succeed())

			ignoreNotFound(k8sClient.Delete(ctx, &rbacv1.ClusterRoleBinding{
				Name: controllerClusterResourceBindingName,
			}))
			ignoreNotFound(k8sClient.Delete(ctx, &rbacv1.ClusterRole{
				Name: controllerClusterResourceRoleName,
			}))
		})

		It("applies raw cluster-scoped items", func() {
			gtr := newRawClusterRoleGlobalTenantResource("gtr-cluster-raw", "gtr-cluster-raw-role")

			createGlobalTenantResource(gtr)

			expectGlobalTenantResourceReady("gtr-cluster-raw")
			expectClusterRoleRules("gtr-cluster-raw-role", []rbacv1.PolicyRule{{
				APIGroups: []string{""},
				Resources: []string{"configmaps"},
				Verbs:     []string{"get", "list"},
			}})
			expectGlobalTenantResourceProcessedClusterRole("gtr-cluster-raw", "gtr-cluster-raw-role")
		})

		It("applies generated cluster-scoped items", func() {
			gtr := newGeneratedClusterRoleGlobalTenantResource("gtr-cluster-generator", "gtr-cluster-generator-role")

			createGlobalTenantResource(gtr)

			expectGlobalTenantResourceReady("gtr-cluster-generator")
			expectClusterRoleRules("gtr-cluster-generator-role", []rbacv1.PolicyRule{{
				APIGroups: []string{""},
				Resources: []string{"secrets"},
				Verbs:     []string{"get"},
			}})
			expectGlobalTenantResourceProcessedClusterRole("gtr-cluster-generator", "gtr-cluster-generator-role")
		})

		It("only allows the managing GlobalTenantResource service account to update created cluster-scoped objects", Label("skip-on-openshift"), func() {
			saName := "gtr-cluster-update-guard"
			clusterRoleName := "gtr-cluster-admission-role"
			writerRoleName := "gtr-cluster-admission-writer"
			writerBindingName := "gtr-cluster-admission-writer-binding"

			defer ignoreNotFound(k8sClient.Delete(ctx, &rbacv1.ClusterRoleBinding{
				Name: writerBindingName,
			}))
			defer ignoreNotFound(k8sClient.Delete(ctx, &rbacv1.ClusterRole{
				Name: writerRoleName,
			}))

			ensureServiceAccount("capsule-system", saName)
			bindServiceAccountToClusterResources(
				"capsule-system",
				saName,
				writerRoleName,
				writerBindingName,
				[]rbacv1.PolicyRule{
					{
						APIGroups: []string{rbacv1.GroupName},
						Resources: []string{"clusterroles"},
						Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
					},
					{
						APIGroups: []string{""},
						Resources: []string{"configmaps"},
						Verbs:     []string{"get", "list"},
					},
				},
			)

			gtr := newRawClusterRoleGlobalTenantResource("gtr-cluster-admission", clusterRoleName)
			gtr.Spec.ServiceAccount = &apimeta.NamespacedRFC1123ObjectReferenceWithNamespace{
				Name:      apimeta.RFC1123Name(saName),
				Namespace: apimeta.RFC1123SubdomainName("capsule-system"),
			}

			createGlobalTenantResource(gtr)
			expectGlobalTenantResourceReady(gtr.Name)
			expectClusterRoleRules(clusterRoleName, []rbacv1.PolicyRule{{
				APIGroups: []string{""},
				Resources: []string{"configmaps"},
				Verbs:     []string{"get", "list"},
			}})
			expectGlobalTenantResourceProcessedClusterRole(gtr.Name, clusterRoleName)

			Eventually(func() error {
				clusterRole := &rbacv1.ClusterRole{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: clusterRoleName}, clusterRole); err != nil {
					return err
				}

				if clusterRole.Annotations == nil {
					clusterRole.Annotations = map[string]string{}
				}
				clusterRole.Annotations["e2e.capsule.dev/update-attempt"] = "admin"

				err := k8sClient.Update(ctx, clusterRole)
				if err == nil {
					return fmt.Errorf("expected cluster role update to be denied")
				}
				if apierrors.IsConflict(err) {
					return err
				}
				if !apierrors.IsForbidden(err) {
					return fmt.Errorf("expected forbidden error, got: %w", err)
				}
				if !strings.Contains(err.Error(), "managed by a global capsule replication") {
					return fmt.Errorf("expected global replication admission denial, got: %w", err)
				}

				return nil
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			replicationClient := impersonationClient(
				serviceAccountUsername("capsule-system", saName),
				serviceAccountGroups("capsule-system"),
			)
			Eventually(func() error {
				clusterRole := &rbacv1.ClusterRole{}
				if err := replicationClient.Get(ctx, types.NamespacedName{Name: clusterRoleName}, clusterRole); err != nil {
					return err
				}

				if clusterRole.Annotations == nil {
					clusterRole.Annotations = map[string]string{}
				}
				clusterRole.Annotations["e2e.capsule.dev/updated-by"] = "manager"

				return replicationClient.Update(ctx, clusterRole)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		})
	})

	It("skips applying resources to terminating namespaces and removes them from processedItems", func() {
		terminatingNamespace := tenantANamespaces[2]
		releaseNamespace := holdNamespaceTerminating(ctx, terminatingNamespace)
		defer releaseNamespace()

		gtr := newRawConfigMapGlobalTenantResource("gtr-skip-terminating-namespace", map[string]string{
			"mode": "active",
		})

		gtr.Spec.TenantSelector = tenantASelector()

		renameFirstRawConfigMap(gtr, "gtr-skip-terminating")

		createGlobalTenantResource(gtr)

		By("verifying non-terminating selected namespaces still receive the resource")
		for _, ns := range tenantANamespaces[:2] {
			expectConfigMapData(ns, "gtr-skip-terminating", map[string]string{
				"mode": "active",
			})
		}

		By("verifying the terminating selected namespace is skipped")
		Consistently(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      "gtr-skip-terminating",
				Namespace: terminatingNamespace,
			}, &corev1.ConfigMap{})
		}, 2*gtr.Spec.ResyncPeriod.Duration, defaultPollInterval).Should(HaveOccurred())

		By("verifying non-selected tenants do not receive the resource")
		for _, ns := range tenantBNamespaces {
			expectConfigMapAbsent(ns, "gtr-skip-terminating")
		}

		By("verifying the terminating namespace item is not kept in processedItems")
		Eventually(func(g Gomega) {
			current := &capsulev1beta2.GlobalTenantResource{}

			g.Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: gtr.Name,
			}, current)).To(Succeed())

			for _, item := range current.Status.ProcessedItems {
				g.Expect(item.Name).To(Equal("gtr-skip-terminating"))

				g.Expect(item.Namespace).ToNot(Equal(terminatingNamespace))
				g.Expect(item.Status).To(Equal(metav1.ConditionTrue))
			}
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	})

	Context("scope handling", func() {
		It("reconciles with scope Namespace", func() {
			gtr := newRawConfigMapGlobalTenantResourceWithScope(
				"gtr-scope-namespace",
				api.ResourceScopeNamespace,
				map[string]string{"mode": "namespace"},
			)
			gtr.Spec.TenantSelector = tenantASelector()
			renameFirstRawConfigMap(gtr, "gtr-scope-namespace")

			createGlobalTenantResource(gtr)

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-scope-namespace", map[string]string{"mode": "namespace"})
			}
			for _, ns := range tenantBNamespaces {
				expectConfigMapAbsent(ns, "gtr-scope-namespace")
			}
		})

		It("accepts scope Tenant", func() {
			gtr := newRawConfigMapGlobalTenantResourceWithScope(
				"gtr-scope-tenant",
				api.ResourceScopeTenant,
				map[string]string{"mode": "tenant"},
			)
			gtr.Spec.TenantSelector = tenantASelector()
			renameFirstRawConfigMap(gtr, "gtr-scope-tenant")

			createGlobalTenantResource(gtr)

			Eventually(func(g Gomega) {
				current := &capsulev1beta2.GlobalTenantResource{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: gtr.Name}, current)).To(Succeed())
				rdy := current.Status.Conditions.GetConditionByType(apimeta.ReadyCondition)
				g.Expect(rdy).ToNot(BeNil())
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		})

		It("accepts scope None", func() {
			gtr := newRawConfigMapGlobalTenantResourceWithScope(
				"gtr-scope-none",
				api.ResourceScopeNone,
				map[string]string{"mode": "none"},
			)
			gtr.Spec.TenantSelector = tenantASelector()
			renameFirstRawConfigMap(gtr, "gtr-scope-none")

			createGlobalTenantResource(gtr)

			Eventually(func(g Gomega) {
				current := &capsulev1beta2.GlobalTenantResource{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: gtr.Name}, current)).To(Succeed())
				rdy := current.Status.Conditions.GetConditionByType(apimeta.ReadyCondition)
				g.Expect(rdy).ToNot(BeNil())
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		})
	})

	Context("multiple GlobalTenantResources", func() {
		It("fails when multiple GlobalTenantResources target the same preexisting object without adoption", func() {
			for _, ns := range tenantANamespaces {
				cm := &corev1.ConfigMap{
					Name:      "gtr-shared-preexisting",
					Namespace: ns,
					Data: map[string]string{
						"existing": "true",
					},
				}
				EventuallyCreation(func() error {
					cm.ResourceVersion = ""
					return k8sClient.Create(ctx, cm)
				}).Should(Succeed())
			}

			gtrA := newRawConfigMapGlobalTenantResource("gtr-collision-preexisting-a", map[string]string{
				"from": "a",
			})
			gtrA.Spec.TenantSelector = tenantASelector()
			gtrA.Spec.Settings.Adopt = new(false)
			renameFirstRawConfigMap(gtrA, "gtr-shared-preexisting")

			gtrB := newRawConfigMapGlobalTenantResource("gtr-collision-preexisting-b", map[string]string{
				"from": "b",
			})
			gtrB.Spec.TenantSelector = tenantASelector()
			gtrB.Spec.Settings.Adopt = new(false)
			renameFirstRawConfigMap(gtrB, "gtr-shared-preexisting")

			createGlobalTenantResource(gtrA)
			createGlobalTenantResource(gtrB)

			expectGlobalTenantResourceFailed("gtr-collision-preexisting-a", "applying of")
			expectGlobalTenantResourceFailed("gtr-collision-preexisting-b", "applying of")

			for _, ns := range tenantANamespaces {
				Eventually(func(g Gomega) {
					cm := &corev1.ConfigMap{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{
						Name:      "gtr-shared-preexisting",
						Namespace: ns,
					}, cm)).To(Succeed())
					g.Expect(cm.Data).To(Equal(map[string]string{
						"existing": "true",
					}))
					g.Expect(cm.Labels).ToNot(HaveKey(managedByLabel))
					g.Expect(cm.Labels).ToNot(HaveKey(createdByLabel))
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
		})

		It("fails when a second GlobalTenantResource targets an object already managed by another GlobalTenantResource without adoption", func() {
			gtrA := newRawConfigMapGlobalTenantResource("gtr-collision-managed-a", map[string]string{
				"owner": "first",
			})
			gtrA.Spec.TenantSelector = tenantASelector()
			gtrA.Spec.Settings.Adopt = new(false)
			renameFirstRawConfigMap(gtrA, "gtr-shared-managed")

			createGlobalTenantResource(gtrA)
			expectGlobalTenantResourceReady("gtr-collision-managed-a")

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-shared-managed", map[string]string{"owner": "first"})
			}

			gtrB := newRawConfigMapGlobalTenantResource("gtr-collision-managed-b", map[string]string{
				"owner": "second",
			})
			gtrB.Spec.TenantSelector = tenantASelector()
			gtrB.Spec.Settings.Adopt = new(false)
			renameFirstRawConfigMap(gtrB, "gtr-shared-managed")

			createGlobalTenantResource(gtrB)
			expectGlobalTenantResourceFailed("gtr-collision-managed-b", "applying of")

			for _, ns := range tenantANamespaces {
				Eventually(func(g Gomega) {
					cm := &corev1.ConfigMap{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{
						Name:      "gtr-shared-managed",
						Namespace: ns,
					}, cm)).To(Succeed())
					g.Expect(cm.Data).To(HaveKeyWithValue("owner", "first"))
					g.Expect(cm.Labels).To(HaveKeyWithValue(managedByLabel, meta.ValueControllerReplications))
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
		})
	})

	Context("impersonation", func() {
		It("fails to apply raw items when the impersonated service account cannot create target resources", func() {
			saName := "gtr-no-create"
			ensureServiceAccount("capsule-system", saName)

			gtr := newRawConfigMapGlobalTenantResource("gtr-sa-no-create", map[string]string{
				"mode": "blocked",
			})
			gtr.Spec.ServiceAccount = &apimeta.NamespacedRFC1123ObjectReferenceWithNamespace{
				Name:      apimeta.RFC1123Name(saName),
				Namespace: apimeta.RFC1123SubdomainName("capsule-system"),
			}
			gtr.Spec.TenantSelector = tenantASelector()
			renameFirstRawConfigMap(gtr, "gtr-blocked-create")

			createGlobalTenantResource(gtr)

			expectGlobalTenantResourceFailed("gtr-sa-no-create", "applying of")

			for _, ns := range tenantANamespaces {
				expectConfigMapAbsent(ns, "gtr-blocked-create")
			}
		})

		It("fails to render generators when the impersonated service account cannot read context resources", func() {
			saName := "gtr-no-context-read"
			ensureServiceAccount("capsule-system", saName)

			sourceNs := prefix + "-context-source"
			sourceNamespace := &corev1.Namespace{
				Name: sourceNs,
			}
			EventuallyCreation(func() error { return k8sClient.Create(ctx, sourceNamespace) }).Should(Succeed())
			defer ForceDeleteNamespace(ctx, sourceNs)

			sourceSecret := &corev1.Secret{
				Name:      "ctx-secret",
				Namespace: sourceNs,
				Labels: map[string]string{
					"pullsecret.company.com": "true",
				},
				Type:       corev1.SecretTypeOpaque,
				StringData: map[string]string{".dockerconfigjson": "e30="},
			}
			EventuallyCreation(func() error { return k8sClient.Create(ctx, sourceSecret) }).Should(Succeed())

			for _, ns := range tenantANamespaces {
				bindServiceAccountToConfigMapWriter("capsule-system", saName, ns)
			}

			gtr := &capsulev1beta2.GlobalTenantResource{
				Name: "gtr-sa-no-context-read",
				Labels: map[string]string{
					"e2e.capsule.dev/test-suite": "true",
				},
				Spec: capsulev1beta2.GlobalTenantResourceSpec{
					Scope: api.ResourceScopeNamespace,
					ServiceAccount: &apimeta.NamespacedRFC1123ObjectReferenceWithNamespace{
						Name:      apimeta.RFC1123Name(saName),
						Namespace: apimeta.RFC1123SubdomainName("capsule-system"),
					},
					TenantSelector: tenantASelector(),
					TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
						ResyncPeriod:    metav1.Duration{Duration: 5 * time.Second},
						PruningOnDelete: new(true),
						Resources: []capsulev1beta2.ResourceSpec{{
							Context: &template.TemplateContext{
								Resources: []*template.TemplateResourceReference{{
									Index:      "secrets",
									APIVersion: "v1",
									Kind:       "Secret",
									Namespace:  sourceNs,
									Selector: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"pullsecret.company.com": "true",
										},
									},
								}},
							},
							Generators: []capsulev1beta2.TemplateItemSpec{{
								MissingKey: "error",
								Template: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: gtr-blocked-context
data:
  count: '{{ if $.secrets }}{{ len $.secrets }}{{ else }}0{{ end }}'
`,
							}},
						}},
					},
				},
			}

			createGlobalTenantResource(gtr)

			expectGlobalTenantResourceFailed("gtr-sa-no-context-read", "forbidden")

			for _, ns := range tenantANamespaces {
				expectConfigMapAbsent(ns, "gtr-blocked-context")
			}
		})

		It("fails to replicate namespacedItems when the impersonated service account cannot read source resources", func() {
			saName := "gtr-no-namespaceditem-read"
			ensureServiceAccount("capsule-system", saName)

			sourceNs := prefix + "-source-items"
			sourceNamespace := &corev1.Namespace{
				Name: sourceNs,
			}
			EventuallyCreation(func() error { return k8sClient.Create(ctx, sourceNamespace) }).Should(Succeed())
			defer ForceDeleteNamespace(ctx, sourceNs)

			sourceSecret := &corev1.Secret{
				Name:      "source-secret",
				Namespace: sourceNs,
				Labels: map[string]string{
					"replicate": "true",
				},
				Type:       corev1.SecretTypeOpaque,
				StringData: map[string]string{"token": "abc"},
			}
			EventuallyCreation(func() error { return k8sClient.Create(ctx, sourceSecret) }).Should(Succeed())

			for _, ns := range tenantANamespaces {
				bindServiceAccountToSecretWriter("capsule-system", saName, ns)
			}

			gtr := &capsulev1beta2.GlobalTenantResource{
				Name: "gtr-impersonation-no-namespaceditem-read",
				Labels: map[string]string{
					"e2e.capsule.dev/test-suite": "true",
				},
				Spec: capsulev1beta2.GlobalTenantResourceSpec{
					Scope: api.ResourceScopeNamespace,
					ServiceAccount: &apimeta.NamespacedRFC1123ObjectReferenceWithNamespace{
						Name:      apimeta.RFC1123Name(saName),
						Namespace: apimeta.RFC1123SubdomainName("capsule-system"),
					},
					TenantSelector: tenantASelector(),
					TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
						ResyncPeriod:    metav1.Duration{Duration: 5 * time.Second},
						PruningOnDelete: new(true),
						Resources: []capsulev1beta2.ResourceSpec{{
							NamespacedItems: []template.ResourceReference{{
								APIVersion: "v1",
								Kind:       "Secret",
								Namespace:  sourceNs,
								Selector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"replicate": "true",
									},
								},
							}},
						}},
					},
				},
			}

			createGlobalTenantResource(gtr)

			expectGlobalTenantResourceFailed("gtr-impersonation-no-namespaceditem-read", "forbidden")

			for _, ns := range tenantANamespaces {
				expectSecretAbsent(ns, "source-secret")
			}
		})

		It("only allows the managing GlobalTenantResource service account to update created objects", Label("skip-on-openshift"), func() {
			saName := "gtr-update-guard"
			targetNamespace := tenantANamespaces[0]
			configMapName := "gtr-admission-protected"

			ensureServiceAccount("capsule-system", saName)
			for _, ns := range tenantANamespaces {
				bindServiceAccountToConfigMapWriter("capsule-system", saName, ns)
			}

			gtr := newRawConfigMapGlobalTenantResource("gtr-sa-update-guard", map[string]string{
				"mode": "managed",
			})
			gtr.Spec.ServiceAccount = &apimeta.NamespacedRFC1123ObjectReferenceWithNamespace{
				Name:      apimeta.RFC1123Name(saName),
				Namespace: apimeta.RFC1123SubdomainName("capsule-system"),
			}
			gtr.Spec.TenantSelector = tenantASelector()
			renameFirstRawConfigMap(gtr, configMapName)

			createGlobalTenantResource(gtr)
			expectGlobalTenantResourceReady(gtr.Name)
			expectConfigMapData(targetNamespace, configMapName, map[string]string{"mode": "managed"})
			expectManagedLabelsOnConfigMap(targetNamespace, configMapName, true)

			tenantOwnerClient := impersonationClient(tenantAOwner.Name, withDefaultGroups([]string{tenantAOwner.Name}))
			Eventually(func() error {
				cm := &corev1.ConfigMap{}
				if err := tenantOwnerClient.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: targetNamespace}, cm); err != nil {
					return err
				}

				cm.Data["mode"] = "tenant-owner"

				err := tenantOwnerClient.Update(ctx, cm)
				if err == nil {
					return fmt.Errorf("expected tenant owner update to be denied")
				}
				if apierrors.IsConflict(err) {
					return err
				}
				if !apierrors.IsForbidden(err) {
					return fmt.Errorf("expected forbidden error, got: %w", err)
				}
				if !strings.Contains(err.Error(), "managed by a global capsule replication") {
					return fmt.Errorf("expected global replication admission denial, got: %w", err)
				}

				return nil
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			replicationClient := impersonationClient(
				serviceAccountUsername("capsule-system", saName),
				serviceAccountGroups("capsule-system"),
			)
			Eventually(func() error {
				cm := &corev1.ConfigMap{}
				if err := replicationClient.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: targetNamespace}, cm); err != nil {
					return err
				}

				cm.Data["mode"] = "service-account"

				return replicationClient.Update(ctx, cm)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		})

		It("fails to prune replicated resources when the impersonated service account cannot delete them", Label("skip-on-openshift"), func() {
			saCreate := "gtr-creator-ok"
			saNoDelete := "gtr-creator-no-delete"

			ensureServiceAccount("capsule-system", saCreate)
			ensureServiceAccount("capsule-system", saNoDelete)

			for _, ns := range tenantANamespaces {
				bindServiceAccountToConfigMapWriter("capsule-system", saCreate, ns)
				bindServiceAccountToConfigMapWriter("capsule-system", saNoDelete, ns)
			}

			gtr := newRawConfigMapGlobalTenantResource("gtr-sa-no-prune", map[string]string{
				"mode": "created",
			})
			gtr.Spec.ServiceAccount = &apimeta.NamespacedRFC1123ObjectReferenceWithNamespace{
				Name:      apimeta.RFC1123Name(saCreate),
				Namespace: apimeta.RFC1123SubdomainName("capsule-system"),
			}
			gtr.Spec.TenantSelector = tenantASelector()
			gtr.Spec.PruningOnDelete = new(true)
			renameFirstRawConfigMap(gtr, "gtr-prune-protected")

			createGlobalTenantResource(gtr)
			expectGlobalTenantResourceReady("gtr-sa-no-prune")

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-prune-protected", map[string]string{"mode": "created"})
			}

			Eventually(func() error {
				current := &capsulev1beta2.GlobalTenantResource{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: gtr.Name}, current); err != nil {
					return err
				}
				current.Spec.ServiceAccount = &apimeta.NamespacedRFC1123ObjectReferenceWithNamespace{
					Name:      apimeta.RFC1123Name(saNoDelete),
					Namespace: apimeta.RFC1123SubdomainName("capsule-system"),
				}
				return k8sClient.Update(ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			Eventually(func(g Gomega) {
				current := &capsulev1beta2.GlobalTenantResource{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: gtr.Name}, current)).To(Succeed())
				g.Expect(current.Status.ServiceAccount).ToNot(BeNil())
				g.Expect(current.Status.ServiceAccount.Name).To(Equal(apimeta.RFC1123Name(saNoDelete)))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			By("protecting the ServiceAccount referenced by GlobalTenantResource status")
			serviceAccount := &corev1.ServiceAccount{
				Name:      saNoDelete,
				Namespace: "capsule-system",
			}
			Eventually(func() bool {
				err := k8sClient.Delete(ctx, serviceAccount, client.DryRunAll)

				return apierrors.IsForbidden(err)
			}, defaultTimeoutInterval, defaultPollInterval).Should(BeTrue())

			Expect(k8sClient.Delete(ctx, gtr)).To(Succeed())

			for _, ns := range tenantANamespaces {
				Eventually(func(g Gomega) {
					cm := &corev1.ConfigMap{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "gtr-prune-protected", Namespace: ns}, cm)).To(Succeed())
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
		})
	})

	Context("adoption", func() {
		It("fails on preexisting objects when adoption is disabled", func() {
			for _, ns := range tenantANamespaces {
				cm := &corev1.ConfigMap{
					Name:      "gtr-adopt-me",
					Namespace: ns,
					Data: map[string]string{
						"existing": "true",
					},
				}
				EventuallyCreation(func() error {
					cm.ResourceVersion = ""
					return k8sClient.Create(ctx, cm)
				}).Should(Succeed())
			}

			gtr := newRawConfigMapGlobalTenantResource("gtr-adoption-disabled", map[string]string{
				"mode": "new",
			})
			gtr.Spec.TenantSelector = tenantASelector()
			gtr.Spec.Settings.Adopt = new(false)
			renameFirstRawConfigMap(gtr, "gtr-adopt-me")

			createGlobalTenantResource(gtr)

			expectGlobalTenantResourceFailed("gtr-adoption-disabled", "applying of")

			for _, ns := range tenantANamespaces {
				Eventually(func(g Gomega) {
					cm := &corev1.ConfigMap{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "gtr-adopt-me", Namespace: ns}, cm)).To(Succeed())
					g.Expect(cm.Data).To(Equal(map[string]string{"existing": "true"}))
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
		})

		It("adopts preexisting objects when adoption is enabled", func() {
			for _, ns := range tenantANamespaces {
				cm := &corev1.ConfigMap{
					Name:      "gtr-adopt-me-enabled",
					Namespace: ns,
					Data: map[string]string{
						"existing": "true",
					},
				}
				EventuallyCreation(func() error {
					cm.ResourceVersion = ""
					return k8sClient.Create(ctx, cm)
				}).Should(Succeed())
			}

			gtr := newRawConfigMapGlobalTenantResource("gtr-adoption-enabled", map[string]string{
				"mode": "adopted",
				"foo":  "bar",
			})
			gtr.Spec.TenantSelector = tenantASelector()
			gtr.Spec.Settings.Adopt = new(true)
			renameFirstRawConfigMap(gtr, "gtr-adopt-me-enabled")

			createGlobalTenantResource(gtr)
			expectGlobalTenantResourceReady("gtr-adoption-enabled")

			for _, ns := range tenantANamespaces {
				Eventually(func(g Gomega) {
					cm := &corev1.ConfigMap{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "gtr-adopt-me-enabled", Namespace: ns}, cm)).To(Succeed())
					g.Expect(cm.Data).To(HaveKeyWithValue("mode", "adopted"))
					g.Expect(cm.Data).To(HaveKeyWithValue("foo", "bar"))
					g.Expect(cm.Labels).To(HaveKeyWithValue(managedByLabel, meta.ValueControllerReplications))
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
		})
	})

	Context("prune on selector drift", Label("skip-on-openshift"), func() {
		It("prunes objects from tenants that stop matching tenantSelector", func() {
			gtr := newRawConfigMapGlobalTenantResource("gtr-tenant-selector-prune", map[string]string{
				"mode": "both",
			})
			gtr.Spec.TenantSelector = metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "energy",
					Operator: metav1.LabelSelectorOpIn,
					Values:   []string{energyA, energyB},
				}},
			}
			renameFirstRawConfigMap(gtr, "gtr-tenant-selector-prune")

			createGlobalTenantResource(gtr)

			for _, ns := range append(tenantANamespaces, tenantBNamespaces...) {
				expectConfigMapData(ns, "gtr-tenant-selector-prune", map[string]string{"mode": "both"})
			}

			Eventually(func() error {
				current := &capsulev1beta2.GlobalTenantResource{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: gtr.Name}, current); err != nil {
					return err
				}
				current.Spec.TenantSelector = tenantASelector()
				return k8sClient.Update(ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-tenant-selector-prune", map[string]string{"mode": "both"})
			}
			for _, ns := range tenantBNamespaces {
				expectConfigMapDeleted(ns, "gtr-tenant-selector-prune")
			}
		})

		It("prunes objects from namespaces that stop matching namespaceSelector", func() {
			for _, ns := range []string{tenantANamespaces[0], tenantANamespaces[1]} {
				Eventually(func() error {
					n := &corev1.Namespace{}
					if err := k8sClient.Get(ctx, types.NamespacedName{Name: ns}, n); err != nil {
						return err
					}
					lbls := n.GetLabels()
					lbls["replicate"] = "true"
					n.SetLabels(lbls)
					return k8sClient.Update(ctx, n)
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}

			gtr := newRawConfigMapGlobalTenantResource("gtr-namespace-selector-prune", map[string]string{
				"mode": "selected",
			})
			gtr.Spec.TenantSelector = tenantASelector()
			gtr.Spec.Resources[0].NamespaceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{"replicate": "true"},
			}
			renameFirstRawConfigMap(gtr, "gtr-namespace-selector-prune")

			createGlobalTenantResource(gtr)

			expectConfigMapData(tenantANamespaces[0], "gtr-namespace-selector-prune", map[string]string{"mode": "selected"})
			expectConfigMapData(tenantANamespaces[1], "gtr-namespace-selector-prune", map[string]string{"mode": "selected"})

			Eventually(func() error {
				n := &corev1.Namespace{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: tenantANamespaces[1]}, n); err != nil {
					return err
				}
				lbls := n.GetLabels()
				delete(lbls, "replicate")
				n.SetLabels(lbls)
				return k8sClient.Update(ctx, n)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			expectConfigMapData(tenantANamespaces[0], "gtr-namespace-selector-prune", map[string]string{"mode": "selected"})
			expectConfigMapDeleted(tenantANamespaces[1], "gtr-namespace-selector-prune")
		})

		It("lets other controllers release finalizers on pruned unprotected objects", Label("prune-finalizers"), func() {
			const (
				name      = "gtr-prune-finalizer"
				finalizer = "example.com/hold"
			)
			gtr := newRawConfigMapGlobalTenantResource(name, map[string]string{"mode": "both"})
			gtr.Spec.TenantSelector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "energy", Operator: metav1.LabelSelectorOpIn, Values: []string{energyA, energyB},
			}}}
			gtr.Spec.Resources[0].Policy = &apiruntime.ResourceReplicationPolicy{Protect: new(false), Deletion: apiruntime.ResourceDeletionPolicyRemove}
			renameFirstRawConfigMap(gtr, name)
			createGlobalTenantResource(gtr)
			for _, ns := range allNamespaces {
				expectConfigMapData(ns, name, map[string]string{"mode": "both"})
			}

			ownerA := impersonationClient(tenantAOwner.Name, withDefaultGroups([]string{tenantAOwner.Name}))
			ownerB := impersonationClient(tenantBOwner.Name, withDefaultGroups([]string{tenantBOwner.Name}))
			held := map[string]client.Client{tenantANamespaces[0]: ownerA, tenantBNamespaces[0]: ownerB}

			By("holding the copies with a third-party finalizer")
			for ns := range held {
				DeferCleanup(func() {
					Eventually(func() error {
						cm := &corev1.ConfigMap{}
						if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, cm); err != nil {
							return client.IgnoreNotFound(err)
						}
						if !controllerutil.RemoveFinalizer(cm, finalizer) {
							return nil
						}

						return client.IgnoreNotFound(k8sClient.Update(ctx, cm))
					}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
				})
			}
			for ns, actor := range held {
				Eventually(func(g Gomega) {
					cm := &corev1.ConfigMap{}
					g.Expect(actor.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, cm)).To(Succeed())
					g.Expect(cm.Labels).To(HaveKeyWithValue(managedByLabel, meta.ValueControllerReplications))
					if !controllerutil.ContainsFinalizer(cm, finalizer) {
						cm.Finalizers = append(cm.Finalizers, finalizer)
						g.Expect(actor.Update(ctx, cm)).To(Succeed())
					}
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}

			By("removing tenant A from the selection")
			Eventually(func() error {
				tnt := &capsulev1beta2.Tenant{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(tenantA), tnt); err != nil {
					return err
				}
				tnt.Labels["energy"] = "eclipse-" + prefix

				return k8sClient.Update(ctx, tnt)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			key := types.NamespacedName{Namespace: tenantANamespaces[0], Name: name}
			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
				g.Expect(cm.DeletionTimestamp).NotTo(BeNil())
				g.Expect(cm.Finalizers).To(ContainElement(finalizer))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: tenantANamespaces[1], Name: name}, &corev1.ConfigMap{}))
			}, defaultTimeoutInterval, defaultPollInterval).Should(BeTrue())

			Eventually(func(g Gomega) {
				current := &capsulev1beta2.GlobalTenantResource{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: gtr.Name}, current)).To(Succeed())
				namespaces := make([]string, 0, len(current.Status.ProcessedItems))
				for _, item := range current.Status.ProcessedItems {
					if item.Name == name {
						namespaces = append(namespaces, item.Namespace)
					}
				}
				g.Expect(namespaces).NotTo(ContainElement(tenantANamespaces[0]))
				g.Expect(namespaces).To(ContainElement(tenantBNamespaces[0]))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			By("denying a finalizer removal that also changes the terminating object")
			for _, change := range []func(*corev1.ConfigMap){
				func(cm *corev1.ConfigMap) { cm.Data["mode"] = "tampered" },
				func(cm *corev1.ConfigMap) { cm.Labels["tampered"] = "true" },
			} {
				Eventually(func() error {
					cm := &corev1.ConfigMap{}
					if err := ownerA.Get(ctx, key, cm); err != nil {
						return err
					}
					controllerutil.RemoveFinalizer(cm, finalizer)
					change(cm)
					err := ownerA.Update(ctx, cm)
					if err == nil {
						return StopTrying("tenant owner changed a terminating replicated object")
					}
					if apierrors.IsConflict(err) {
						return err
					}
					if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "protected by a capsule replication") {
						return StopTrying(fmt.Sprintf("expected replication protection denial, got: %v", err))
					}

					return nil
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
			Expect(cm.Finalizers).To(ContainElement(finalizer))
			Expect(cm.Data).To(Equal(map[string]string{"mode": "both"}))
			Expect(cm.Labels).NotTo(HaveKey("tampered"))

			By("allowing the third-party controller to release its finalizer")
			Eventually(func() error {
				cm := &corev1.ConfigMap{}
				if err := ownerA.Get(ctx, key, cm); err != nil {
					return err
				}
				controllerutil.RemoveFinalizer(cm, finalizer)

				return ownerA.Update(ctx, cm)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.ConfigMap{}))
			}, defaultTimeoutInterval, defaultPollInterval).Should(BeTrue())

			By("keeping tenant B's still selected copy unaffected")
			keyB := types.NamespacedName{Namespace: tenantBNamespaces[0], Name: name}
			Consistently(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, keyB, cm)).To(Succeed())
				g.Expect(cm.DeletionTimestamp).To(BeNil())
				g.Expect(cm.Finalizers).To(ContainElement(finalizer))
				g.Expect(cm.Data).To(Equal(map[string]string{"mode": "both"}))
			}, 3*time.Second, defaultPollInterval).Should(Succeed())
			expectConfigMapData(tenantBNamespaces[1], name, map[string]string{"mode": "both"})
			Eventually(func() error {
				cm := &corev1.ConfigMap{}
				if err := ownerB.Get(ctx, keyB, cm); err != nil {
					return err
				}
				controllerutil.RemoveFinalizer(cm, finalizer)

				return ownerB.Update(ctx, cm)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		})
	})

	Context("selection and fan-out", func() {
		It("applies raw items to all namespaces of the selected tenants", func() {
			gtr := newRawConfigMapGlobalTenantResource("gtr-apply-selected-tenants", map[string]string{
				"mode": "solar",
			})
			gtr.Spec.TenantSelector = tenantASelector()
			renameFirstRawConfigMap(gtr, "gtr-shared-config")

			createGlobalTenantResource(gtr)

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-shared-config", map[string]string{"mode": "solar"})
			}
			for _, ns := range tenantBNamespaces {
				expectConfigMapAbsent(ns, "gtr-shared-config")
			}
		})

		It("applies only to namespaces matching namespaceSelector within the selected tenants", func() {
			for _, ns := range []string{tenantANamespaces[0], tenantANamespaces[1]} {
				Eventually(func() error {
					n := &corev1.Namespace{}
					if err := k8sClient.Get(ctx, types.NamespacedName{Name: ns}, n); err != nil {
						return err
					}
					labels := n.GetLabels()
					labels["replicate"] = "true"
					n.SetLabels(labels)
					return k8sClient.Update(ctx, n)
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}

			gtr := newRawConfigMapGlobalTenantResource("gtr-tenant-and-namespace-selector", map[string]string{
				"mode": "filtered",
			})
			gtr.Spec.TenantSelector = tenantASelector()
			gtr.Spec.Resources[0].NamespaceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{"replicate": "true"},
			}
			renameFirstRawConfigMap(gtr, "gtr-filtered-config")

			createGlobalTenantResource(gtr)

			expectConfigMapData(tenantANamespaces[0], "gtr-filtered-config", map[string]string{"mode": "filtered"})
			expectConfigMapData(tenantANamespaces[1], "gtr-filtered-config", map[string]string{"mode": "filtered"})
			expectConfigMapAbsent(tenantANamespaces[2], "gtr-filtered-config")

			for _, ns := range tenantBNamespaces {
				expectConfigMapAbsent(ns, "gtr-filtered-config")
			}
		})
	})

	Context("apply lifecycle", func() {
		It("updates previously applied objects across all selected namespaces", func() {
			gtr := newRawConfigMapGlobalTenantResource("gtr-update", map[string]string{"mode": "before"})
			gtr.Spec.TenantSelector = tenantASelector()
			renameFirstRawConfigMap(gtr, "gtr-update-config")

			createGlobalTenantResource(gtr)

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-update-config", map[string]string{"mode": "before"})
			}

			Eventually(func() error {
				current := &capsulev1beta2.GlobalTenantResource{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: gtr.Name}, current); err != nil {
					return err
				}

				current.Spec.Resources[0].RawItems[0] = capsulev1beta2.RawExtension{
					Object: &corev1.ConfigMap{
						APIVersion: "v1",
						Kind:       "ConfigMap",
						Name:       "gtr-update-config",
						Data: map[string]string{
							"mode": "after",
							"foo":  "bar",
						},
					},
				}

				return k8sClient.Update(ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-update-config", map[string]string{
					"mode": "after",
					"foo":  "bar",
				})
			}
		})

		It("prunes applied objects on delete when pruningOnDelete is enabled", func() {
			gtr := newRawConfigMapGlobalTenantResource("gtr-prune-enabled", map[string]string{"mode": "prune"})
			gtr.Spec.TenantSelector = tenantASelector()
			gtr.Spec.PruningOnDelete = new(true)
			renameFirstRawConfigMap(gtr, "gtr-pruned")

			createGlobalTenantResource(gtr)

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-pruned", map[string]string{"mode": "prune"})
			}

			Expect(k8sClient.Delete(ctx, gtr)).To(Succeed())

			for _, ns := range tenantANamespaces {
				expectConfigMapDeleted(ns, "gtr-pruned")
			}
		})

		It("keeps applied objects on delete when pruningOnDelete is disabled", func() {
			gtr := newRawConfigMapGlobalTenantResource("gtr-prune-disabled", map[string]string{"mode": "keep"})
			gtr.Spec.TenantSelector = tenantASelector()
			gtr.Spec.PruningOnDelete = new(false)
			renameFirstRawConfigMap(gtr, "gtr-kept")

			createGlobalTenantResource(gtr)

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-kept", map[string]string{"mode": "keep"})
			}

			Expect(k8sClient.Delete(ctx, gtr)).To(Succeed())

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-kept", map[string]string{"mode": "keep"})
			}
		})
	})

	Context("namespace target enforcement", func() {
		It("forces raw items into the iterated namespace even if metadata.namespace is set elsewhere", func() {
			gtr := &capsulev1beta2.GlobalTenantResource{
				Name: "gtr-raw-target-namespace",
				Labels: map[string]string{
					"e2e.capsule.dev/test-suite": "true",
				},
				Spec: capsulev1beta2.GlobalTenantResourceSpec{
					Scope:          api.ResourceScopeNamespace,
					TenantSelector: tenantASelector(),
					TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
						ResyncPeriod:    metav1.Duration{Duration: 5 * time.Second},
						PruningOnDelete: new(true),
						Resources: []capsulev1beta2.ResourceSpec{{
							RawItems: []capsulev1beta2.RawExtension{{
								Object: &corev1.ConfigMap{
									APIVersion: "v1",
									Kind:       "ConfigMap",
									Name:       "gtr-raw-namespace-enforced",
									Namespace:  "kube-system",
									Data: map[string]string{
										"source": "raw",
									},
								},
							}},
						}},
					},
				},
			}

			createGlobalTenantResource(gtr)

			for _, ns := range tenantANamespaces {
				Eventually(func(g Gomega) {
					cm := &corev1.ConfigMap{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "gtr-raw-namespace-enforced", Namespace: ns}, cm)).To(Succeed())
					g.Expect(cm.Namespace).To(Equal(ns))
					g.Expect(cm.Data).To(HaveKeyWithValue("source", "raw"))
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}

			expectConfigMapAbsent("kube-system", "gtr-raw-namespace-enforced")
		})
	})

	Context("raw and generator merge", func() {
		It("merges raw items and generators when they target the same object", func() {
			gtr := &capsulev1beta2.GlobalTenantResource{
				Name: "gtr-raw-and-generator-same-object",
				Labels: map[string]string{
					"e2e.capsule.dev/test-suite": "true",
				},
				Spec: capsulev1beta2.GlobalTenantResourceSpec{
					Scope:          api.ResourceScopeNamespace,
					TenantSelector: tenantASelector(),
					TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
						ResyncPeriod:    metav1.Duration{Duration: 5 * time.Second},
						PruningOnDelete: new(true),
						Resources: []capsulev1beta2.ResourceSpec{{
							RawItems: []capsulev1beta2.RawExtension{{
								Object: &corev1.ConfigMap{
									APIVersion: "v1",
									Kind:       "ConfigMap",
									Name:       "gtr-shared-merge",
									Data: map[string]string{
										"static": "raw",
									},
								},
							}},
							Generators: []capsulev1beta2.TemplateItemSpec{{
								MissingKey: "error",
								Template: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: gtr-shared-merge
data:
  generated-{{ .namespace.metadata.name }}: "true"
`,
							}},
						}},
					},
				},
			}

			createGlobalTenantResource(gtr)

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-shared-merge", map[string]string{
					"static":                        "raw",
					fmt.Sprintf("generated-%s", ns): "true",
				})
			}
		})
	})

	Context("context loading", func() {
		It("allows context loading from another namespace", func() {
			sourceNs := prefix + "-shared-context"
			sourceNamespace := &corev1.Namespace{
				Name: sourceNs,
			}
			EventuallyCreation(func() error { return k8sClient.Create(ctx, sourceNamespace) }).Should(Succeed())
			defer ForceDeleteNamespace(ctx, sourceNs)

			for _, name := range []string{"ctx-1", "ctx-2"} {
				sec := &corev1.Secret{
					Name:      name,
					Namespace: sourceNs,
					Labels: map[string]string{
						"pullsecret.company.com": "true",
					},
					Type:       corev1.SecretTypeOpaque,
					StringData: map[string]string{".dockerconfigjson": "e30="},
				}
				EventuallyCreation(func() error {
					sec.ResourceVersion = ""
					return k8sClient.Create(ctx, sec)
				}).Should(Succeed())
			}

			gtr := &capsulev1beta2.GlobalTenantResource{
				Name: "gtr-context-cross-namespace",
				Labels: map[string]string{
					"e2e.capsule.dev/test-suite": "true",
				},
				Spec: capsulev1beta2.GlobalTenantResourceSpec{
					Scope:          api.ResourceScopeNamespace,
					TenantSelector: tenantASelector(),
					TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
						ResyncPeriod:    metav1.Duration{Duration: 5 * time.Second},
						PruningOnDelete: new(true),
						Resources: []capsulev1beta2.ResourceSpec{{
							Context: &template.TemplateContext{
								Resources: []*template.TemplateResourceReference{{
									Index:      "secrets",
									APIVersion: "v1",
									Kind:       "Secret",
									Namespace:  sourceNs,
									Selector: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"pullsecret.company.com": "true",
										},
									},
								}},
							},
							Generators: []capsulev1beta2.TemplateItemSpec{{
								MissingKey: "error",
								Template: `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: gtr-context-count
data:
  count: '{{ if $.secrets }}{{ len $.secrets }}{{ else }}0{{ end }}'
`,
							}},
						}},
					},
				},
			}

			createGlobalTenantResource(gtr)

			for _, ns := range tenantANamespaces {
				expectConfigMapData(ns, "gtr-context-count", map[string]string{"count": "2"})
			}
		})
	})
})

func newRawConfigMapGlobalTenantResource(name string, data map[string]string) *capsulev1beta2.GlobalTenantResource {
	return &capsulev1beta2.GlobalTenantResource{
		Name: name,
		Labels: map[string]string{
			"e2e.capsule.dev/test-suite": "true",
		},
		Spec: capsulev1beta2.GlobalTenantResourceSpec{
			Scope: api.ResourceScopeNamespace,
			TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
				ResyncPeriod:    metav1.Duration{Duration: 5 * time.Second},
				PruningOnDelete: new(true),
				Resources: []capsulev1beta2.ResourceSpec{{
					RawItems: []capsulev1beta2.RawExtension{{
						Object: &corev1.ConfigMap{
							APIVersion: "v1",
							Kind:       "ConfigMap",
							Name:       "shared-config",
							Data:       data,
						},
					}},
					AdditionalMetadata: &api.AdditionalMetadataSpec{
						Labels: map[string]string{
							"extra-label": "set-by-gtr",
						},
					},
				}},
			},
		},
	}
}

func renameFirstRawConfigMap(gtr *capsulev1beta2.GlobalTenantResource, name string) {
	gtr.Spec.Resources[0].RawItems[0] = capsulev1beta2.RawExtension{
		Object: &corev1.ConfigMap{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       name,
			Data:       gtr.Spec.Resources[0].RawItems[0].RawExtension.Object.(*corev1.ConfigMap).Data,
		},
	}
}

func newRawConfigMapGlobalTenantResourceWithScope(name string, scope api.ResourceScope, data map[string]string) *capsulev1beta2.GlobalTenantResource {
	gtr := newRawConfigMapGlobalTenantResource(name, data)
	gtr.Spec.Scope = scope
	return gtr
}

func newRawClusterRoleGlobalTenantResource(name, clusterRoleName string) *capsulev1beta2.GlobalTenantResource {
	return &capsulev1beta2.GlobalTenantResource{
		Name: name,
		Labels: map[string]string{
			"e2e.capsule.dev/test-suite": "true",
		},
		Spec: capsulev1beta2.GlobalTenantResourceSpec{
			Scope: api.ResourceScopeNone,
			TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
				ResyncPeriod:    metav1.Duration{Duration: 5 * time.Second},
				PruningOnDelete: new(true),
				Resources: []capsulev1beta2.ResourceSpec{{
					RawItems: []capsulev1beta2.RawExtension{{
						Object: &rbacv1.ClusterRole{
							APIVersion: "rbac.authorization.k8s.io/v1",
							Kind:       "ClusterRole",
							Name:       clusterRoleName,
							Labels: map[string]string{
								"e2e.capsule.dev/test-suite": "true",
							},
							Rules: []rbacv1.PolicyRule{{
								APIGroups: []string{""},
								Resources: []string{"configmaps"},
								Verbs:     []string{"get", "list"},
							}},
						},
					}},
				}},
			},
		},
	}
}

func newGeneratedClusterRoleGlobalTenantResource(name, clusterRoleName string) *capsulev1beta2.GlobalTenantResource {
	return &capsulev1beta2.GlobalTenantResource{
		Name: name,
		Labels: map[string]string{
			"e2e.capsule.dev/test-suite": "true",
		},
		Spec: capsulev1beta2.GlobalTenantResourceSpec{
			Scope: api.ResourceScopeNone,
			TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
				ResyncPeriod:    metav1.Duration{Duration: 5 * time.Second},
				PruningOnDelete: new(true),
				Resources: []capsulev1beta2.ResourceSpec{{
					Generators: []capsulev1beta2.TemplateItemSpec{{
						MissingKey: "error",
						Template: fmt.Sprintf(`---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: %s
  labels:
    e2e.capsule.dev/test-suite: "true"
rules:
  - apiGroups:
      - ""
    resources:
      - secrets
    verbs:
      - get
`, clusterRoleName),
					}},
				}},
			},
		},
	}
}

func expectGlobalTenantResourceReady(name string) {
	Eventually(func(g Gomega) {
		current := &capsulev1beta2.GlobalTenantResource{}
		g.Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: name}, current)).To(Succeed())

		rdy := current.Status.Conditions.GetConditionByType(apimeta.ReadyCondition)
		g.Expect(rdy).ToNot(BeNil())
		g.Expect(rdy.Status).To(Equal(metav1.ConditionTrue))
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
}

func expectGlobalTenantResourceFailed(name, msgContains string) {
	Eventually(func(g Gomega) {
		current := &capsulev1beta2.GlobalTenantResource{}
		g.Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: name}, current)).To(Succeed())

		rdy := current.Status.Conditions.GetConditionByType(apimeta.ReadyCondition)
		g.Expect(rdy).ToNot(BeNil())
		g.Expect(rdy.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(rdy.Message).To(ContainSubstring(msgContains))
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
}

func expectClusterRoleRules(name string, expected []rbacv1.PolicyRule) {
	Eventually(func(g Gomega) {
		clusterRole := &rbacv1.ClusterRole{}
		g.Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: name}, clusterRole)).To(Succeed())
		g.Expect(clusterRole.Namespace).To(BeEmpty())
		g.Expect(clusterRole.Labels).To(HaveKeyWithValue("e2e.capsule.dev/test-suite", "true"))
		g.Expect(clusterRole.Labels).To(HaveKeyWithValue(managedByLabel, meta.ValueControllerReplications))
		g.Expect(clusterRole.Labels).To(HaveKeyWithValue(createdByLabel, meta.ValueControllerReplications))
		g.Expect(clusterRole.Rules).To(ConsistOf(expected))
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
}

func expectGlobalTenantResourceProcessedClusterRole(gtrName, clusterRoleName string) {
	Eventually(func(g Gomega) {
		current := &capsulev1beta2.GlobalTenantResource{}
		g.Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: gtrName}, current)).To(Succeed())
		g.Expect(current.Status.ProcessedItems).To(ContainElement(SatisfyAll(
			HaveField("Kind", "ClusterRole"),
			HaveField("Name", clusterRoleName),
			HaveField("Namespace", ""),
			HaveField("Status", metav1.ConditionTrue),
		)))
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
}

func bindServiceAccountToClusterResource(
	saNamespace, saName, clusterRoleName, clusterRoleBindingName string,
	resources, verbs []string,
) {
	bindServiceAccountToClusterResources(
		saNamespace,
		saName,
		clusterRoleName,
		clusterRoleBindingName,
		[]rbacv1.PolicyRule{{
			APIGroups: []string{rbacv1.GroupName},
			Resources: resources,
			Verbs:     verbs,
		}},
	)
}

// cleanupGlobalTenantResources drops the impersonation of every matching
// GlobalTenantResource and then deletes it, waiting until all are gone.
func cleanupGlobalTenantResources(ctx context.Context, selector client.MatchingLabels) {
	Eventually(func() error {
		resources := &capsulev1beta2.GlobalTenantResourceList{}
		if err := k8sClient.List(ctx, resources, selector); err != nil {
			return err
		}

		if len(resources.Items) == 0 {
			return nil
		}

		for i := range resources.Items {
			resource := &resources.Items[i]

			if resource.Spec.ServiceAccount != nil {
				resource.Spec.ServiceAccount = nil

				if err := k8sClient.Update(ctx, resource); err != nil && !apierrors.IsNotFound(err) {
					return err
				}

				continue
			}

			if !resource.DeletionTimestamp.IsZero() {
				continue
			}

			if err := k8sClient.Delete(ctx, resource); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}

		return fmt.Errorf("still have %d GlobalTenantResource(s)", len(resources.Items))
	}, defaultTerminationTimeoutInterval, defaultPollInterval).Should(Succeed())
}

func bindServiceAccountToClusterResources(
	saNamespace, saName, clusterRoleName, clusterRoleBindingName string,
	rules []rbacv1.PolicyRule,
) {
	ctx := context.Background()

	clusterRole := &rbacv1.ClusterRole{
		Name: clusterRoleName,
		Labels: map[string]string{
			"e2e.capsule.dev/test-suite": "true",
		},
		Rules: rules,
	}

	clusterRoleBinding := &rbacv1.ClusterRoleBinding{
		Name: clusterRoleBindingName,
		Subjects: []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      saName,
			Namespace: saNamespace,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     clusterRoleName,
		},
	}

	Eventually(func() error {
		current := &rbacv1.ClusterRole{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: clusterRoleName}, current)
		if apierrors.IsNotFound(err) {
			return k8sClient.Create(ctx, clusterRole)
		}
		if err != nil {
			return err
		}

		current.Labels = clusterRole.Labels
		current.Rules = clusterRole.Rules

		return k8sClient.Update(ctx, current)
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

	Eventually(func() error {
		current := &rbacv1.ClusterRoleBinding{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: clusterRoleBindingName}, current)
		if apierrors.IsNotFound(err) {
			return k8sClient.Create(ctx, clusterRoleBinding)
		}
		if err != nil {
			return err
		}

		current.Subjects = clusterRoleBinding.Subjects
		current.RoleRef = clusterRoleBinding.RoleRef

		return k8sClient.Update(ctx, current)
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
}
