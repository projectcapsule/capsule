// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	"github.com/projectcapsule/capsule/pkg/runtime/quota"
	"github.com/projectcapsule/capsule/pkg/runtime/selectors"
	"github.com/projectcapsule/capsule/pkg/users"
)

var _ = Describe("Quota foreground deletion", Label("ledger", "quota-deletion"), func() {
	const holdFinalizer = "e2e.projectcapsule.dev/quota-deletion"

	DescribeTable("does not recreate dependents of a terminating quota", func(kind string) {
		ctx := context.Background()
		controller := impersonationClient(ControllerServiceAccountFull, users.ServiceAccountGroups(ControllerNamespace))
		suffix := rand.String(6)
		tenants := make([]*capsulev1beta2.Tenant, 2)
		namespaces := make([]*corev1.Namespace, 2)
		for i, prefix := range []string{"a-", "b-"} {
			name := "quota-gc-" + prefix + suffix
			tenants[i] = &capsulev1beta2.Tenant{
				Name: name, Labels: map[string]string{"env": "e2e"},
				Spec: capsulev1beta2.TenantSpec{Owners: rbac.OwnerListSpec{{Name: name, Kind: rbac.UserOwner}}},
			}
			EventuallyCreation(func() error { return k8sClient.Create(ctx, tenants[i]) }).Should(Succeed())
			DeferCleanup(DeleteInBackground, tenants[i])
			TenantReadyTrue(tenants[i])
			namespaces[i] = NewNamespace(name, map[string]string{meta.TenantLabel: name})
			NamespaceCreation(namespaces[i], tenants[i].Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			DeferCleanup(DeleteNamespaceInBackground, ctx, name)
			TenantNamespaceReady(tenants[i], namespaces[i], 1)
		}

		newQuota := func(i int) client.Object {
			name := "quota-gc-" + []string{"a-", "b-"}[i] + suffix
			spec := capsulev1beta2.CustomQuotaSpec{
				Limit:   resource.MustParse("2"),
				Sources: []capsulev1beta2.CustomQuotaSpecSource{{APIVersion: "v1", Kind: "Pod", Operation: quota.OpCount}},
			}
			namespaceSelectors := []selectors.NamespaceSelector{{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{meta.TenantLabel: tenants[i].Name}}}}
			metadata := metav1.ObjectMeta{Name: name, Labels: map[string]string{"env": "e2e"}, Finalizers: []string{holdFinalizer}}
			switch kind {
			case "CustomQuota":
				metadata.Namespace = namespaces[i].Name
				return &capsulev1beta2.CustomQuota{ObjectMeta: metadata, Spec: spec}
			case "GlobalCustomQuota":
				return &capsulev1beta2.GlobalCustomQuota{ObjectMeta: metadata, Spec: capsulev1beta2.GlobalCustomQuotaSpec{CustomQuotaSpec: spec, NamespaceSelectors: namespaceSelectors}}
			default:
				return &capsulev1beta2.GlobalResourceQuota{ObjectMeta: metadata, Spec: capsulev1beta2.GlobalResourceQuotaSpec{
					NamespaceSelectors: namespaceSelectors,
					Quota:              corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("2")}},
				}}
			}
		}
		releaseHold := func(i int) {
			Eventually(func() error {
				current := newQuota(i)
				if err := controller.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
					return client.IgnoreNotFound(err)
				}
				current.SetFinalizers(slices.DeleteFunc(current.GetFinalizers(), func(finalizer string) bool {
					return finalizer == holdFinalizer
				}))
				return controller.Update(ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
		expectReady := func(g Gomega, obj client.Object) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			var observedGeneration int64
			var conditions meta.ConditionList
			switch current := obj.(type) {
			case *capsulev1beta2.CustomQuota:
				observedGeneration, conditions = current.Status.ObservedGeneration, current.Status.Conditions
			case *capsulev1beta2.GlobalCustomQuota:
				observedGeneration, conditions = current.Status.ObservedGeneration, current.Status.Conditions
			case *capsulev1beta2.GlobalResourceQuota:
				observedGeneration, conditions = current.Status.ObservedGeneration, current.Status.Conditions
			}
			g.Expect(observedGeneration).To(Equal(obj.GetGeneration()))
			g.Expect(meta.IsStatusConditionTrue(conditions, meta.ReadyCondition)).To(BeTrue())
		}
		quotas := []client.Object{newQuota(0), newQuota(1)}
		ledgerKeys := make([]client.ObjectKey, 2)
		ledgers := make([]*capsulev1beta2.QuantityLedger, 2)
		for i, obj := range quotas {
			EventuallyCreation(func() error { return k8sClient.Create(ctx, obj) }).Should(Succeed())
			DeferCleanup(func() {
				releaseHold(i)
				DeleteInBackground(obj)
			})
			ledgerKeys[i] = client.ObjectKey{Namespace: ControllerNamespace, Name: obj.GetName()}
			if local, ok := obj.(*capsulev1beta2.CustomQuota); ok {
				ledgerKeys[i].Namespace = local.Namespace
			}
			if native, ok := obj.(*capsulev1beta2.GlobalResourceQuota); ok {
				ledgerKeys[i].Name = native.GetLedgerName()
			}
			ledgers[i] = &capsulev1beta2.QuantityLedger{}
			Eventually(func(g Gomega) {
				expectReady(g, obj)
				g.Expect(k8sClient.Get(ctx, ledgerKeys[i], ledgers[i])).To(Succeed())
				owner := metav1.GetControllerOf(ledgers[i])
				g.Expect(owner).NotTo(BeNil())
				g.Expect(owner.Kind).To(Equal(kind))
				g.Expect(owner.UID).To(Equal(obj.GetUID()))
				g.Expect(owner.BlockOwnerDeletion).To(Equal(new(true)))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}

		if kind == "GlobalResourceQuota" {
			By("keeping managed native-quota ledgers protected from non-Capsule administrators")
			Expect(k8sClient.Delete(ctx, ledgers[1])).To(MatchError(ContainSubstring("Labeling resources as controller managed can only be done by the controller or administrators")))
		}
		currentB := &capsulev1beta2.QuantityLedger{}
		Expect(k8sClient.Get(ctx, ledgerKeys[1], currentB)).To(Succeed())
		Expect(currentB.UID).To(Equal(ledgers[1].UID))
		Expect(currentB.DeletionTimestamp).To(BeNil())

		By("enforcing quota A's limit without consuming tenant B's capacity")
		actorA := ownerClient(tenants[0].Spec.Owners[0].UserSpec)
		for _, name := range []string{"allowed-one", "allowed-two"} {
			pod := MakePod(namespaces[0].Name, name, nil, nil, "nginx:1.27.0", "", "")
			EventuallyCreation(func() error {
				_, err := actorA.CoreV1().Pods(namespaces[0].Name).Create(ctx, pod, metav1.CreateOptions{})
				return err
			}).Should(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})).To(Succeed())
		}
		denial := fmt.Sprintf("creating resource exceeds limit for %s %q", kind, quotas[0].GetName())
		if kind == "GlobalResourceQuota" {
			denial = fmt.Sprintf("resource exceeds GlobalResourceQuota %q", quotas[0].GetName())
		}
		Eventually(func(g Gomega) {
			pod := MakePod(namespaces[0].Name, "denied", nil, nil, "nginx:1.27.0", "", "")
			_, err := actorA.CoreV1().Pods(namespaces[0].Name).Create(ctx, pod, metav1.CreateOptions{})
			if err == nil {
				StopTrying("quota A allowed a third pod beyond its limit").Now()
			}
			g.Expect(err).To(MatchError(ContainSubstring(denial)))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaces[0].Name, Name: "denied"}, &corev1.Pod{})).To(Satisfy(apierrors.IsNotFound))
		actorB := ownerClient(tenants[1].Spec.Owners[0].UserSpec)
		EventuallyCreation(func() error {
			pod := MakePod(namespaces[1].Name, "independent", nil, nil, "nginx:1.27.0", "", "")
			_, err := actorB.CoreV1().Pods(namespaces[1].Name).Create(ctx, pod, metav1.CreateOptions{})
			return err
		}).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaces[1].Name, Name: "independent"}, &corev1.Pod{})).To(Succeed())

		By("repairing a missing ledger while quota A is live")
		Expect(controller.Delete(ctx, ledgers[0])).To(Succeed())
		Eventually(func(g Gomega) {
			current := &capsulev1beta2.QuantityLedger{}
			g.Expect(k8sClient.Get(ctx, ledgerKeys[0], current)).To(Succeed())
			g.Expect(current.UID).NotTo(Equal(ledgers[0].UID))
			g.Expect(current.Spec.TargetRef.UID).To(Equal(quotas[0].GetUID()))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		claimedPod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaces[0].Name, Name: "allowed-one"}, claimedPod)).To(Succeed())
		Eventually(func(g Gomega) {
			current := newQuota(0)
			expectReady(g, current)
			switch q := current.(type) {
			case *capsulev1beta2.CustomQuota:
				g.Expect(q.Status.HasClaimUID(claimedPod.UID)).To(BeTrue())
			case *capsulev1beta2.GlobalCustomQuota:
				g.Expect(q.Status.HasClaimUID(claimedPod.UID)).To(BeTrue())
			}
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("starting foreground deletion while retaining the quota with a test finalizer")
		Expect(k8sClient.Delete(ctx, quotas[0], client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		Eventually(func(g Gomega) {
			current := newQuota(0)
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(quotas[0]), current)).To(Succeed())
			g.Expect(current.GetDeletionTimestamp()).NotTo(BeNil())
			g.Expect(current.GetFinalizers()).To(ContainElement(holdFinalizer))
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, ledgerKeys[0], &capsulev1beta2.QuantityLedger{}))).To(BeTrue(), "garbage collection must remove quota A's ledger")
			if native, ok := quotas[0].(*capsulev1beta2.GlobalResourceQuota); ok {
				g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaces[0].Name, Name: native.GetResourceQuotaName()}, &corev1.ResourceQuota{}))).To(BeTrue(), "garbage collection must remove quota A's projected ResourceQuota")
			}
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("deleting a previously claimed pod after ledger removal while the quota is still terminating")
		Expect(actorA.CoreV1().Pods(namespaces[0].Name).Delete(ctx, claimedPod.Name, metav1.DeleteOptions{GracePeriodSeconds: new(int64(0))})).To(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(claimedPod), &corev1.Pod{})
		}, defaultTimeoutInterval, defaultPollInterval).Should(Satisfy(apierrors.IsNotFound))

		By("admitting a matching create after quota A's ledger is gone, before releasing its finalizer")
		pod := MakePod(namespaces[0].Name, "after-deletion", nil, nil, "nginx:1.27.0", "", "")
		EventuallyCreation(func() error {
			_, err := actorA.CoreV1().Pods(namespaces[0].Name).Create(ctx, pod, metav1.CreateOptions{})
			return err
		}).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})).To(Succeed())

		By("continuing to enforce tenant B's live quota")
		EventuallyCreation(func() error {
			pod := MakePod(namespaces[1].Name, "independent-two", nil, nil, "nginx:1.27.0", "", "")
			_, err := actorB.CoreV1().Pods(namespaces[1].Name).Create(ctx, pod, metav1.CreateOptions{})
			return err
		}).Should(Succeed())
		Eventually(func(g Gomega) {
			pod := MakePod(namespaces[1].Name, "still-denied", nil, nil, "nginx:1.27.0", "", "")
			_, err := actorB.CoreV1().Pods(namespaces[1].Name).Create(ctx, pod, metav1.CreateOptions{})
			if err == nil {
				StopTrying("tenant B's live quota allowed a third pod").Now()
			}
			expected := fmt.Sprintf("creating resource exceeds limit for %s %q", kind, quotas[1].GetName())
			if kind == "GlobalResourceQuota" {
				expected = fmt.Sprintf("resource exceeds GlobalResourceQuota %q", quotas[1].GetName())
			}
			g.Expect(err).To(MatchError(ContainSubstring(expected)))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaces[1].Name, Name: "still-denied"}, &corev1.Pod{})).To(Satisfy(apierrors.IsNotFound))
		Expect(actorA.CoreV1().Pods(namespaces[0].Name).Delete(ctx, "after-deletion", metav1.DeleteOptions{GracePeriodSeconds: new(int64(0))})).To(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		}, defaultTimeoutInterval, defaultPollInterval).Should(Satisfy(apierrors.IsNotFound))

		By("requesting reconciliation of the terminating quota")
		Eventually(func() error {
			current := newQuota(0)
			if err := controller.Get(ctx, client.ObjectKeyFromObject(quotas[0]), current); err != nil {
				return err
			}
			annotations := current.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[meta.ReconcileAnnotation] = "foreground-deletion"
			current.SetAnnotations(annotations)
			return controller.Update(ctx, current)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("leaving the terminating quota's dependents absent and tenant B unchanged")
		Consistently(func(g Gomega) {
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, ledgerKeys[0], &capsulev1beta2.QuantityLedger{}))).To(BeTrue(), "terminating quota recreated its ledger")
			if native, ok := quotas[0].(*capsulev1beta2.GlobalResourceQuota); ok {
				g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespaces[0].Name, Name: native.GetResourceQuotaName()}, &corev1.ResourceQuota{}))).To(BeTrue(), "terminating quota recreated its projected ResourceQuota")
			}
			g.Expect(k8sClient.Get(ctx, ledgerKeys[1], currentB)).To(Succeed())
			g.Expect(currentB.UID).To(Equal(ledgers[1].UID))
			g.Expect(currentB.DeletionTimestamp).To(BeNil())
		}, 5*time.Second, defaultPollInterval).Should(Succeed())

		By("releasing the test finalizer and completing foreground deletion")
		releaseHold(0)
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(quotas[0]), newQuota(0))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Satisfy(apierrors.IsNotFound))
		Expect(k8sClient.Get(ctx, ledgerKeys[0], &capsulev1beta2.QuantityLedger{})).To(Satisfy(apierrors.IsNotFound))

		By("allowing a new quota with the same name to create its own ledger")
		recreated := newQuota(0)
		EventuallyCreation(func() error { return k8sClient.Create(ctx, recreated) }).Should(Succeed())
		Expect(recreated.GetUID()).NotTo(Equal(quotas[0].GetUID()))
		recreatedLedgerKey := ledgerKeys[0]
		if native, ok := recreated.(*capsulev1beta2.GlobalResourceQuota); ok {
			recreatedLedgerKey.Name = native.GetLedgerName()
		}
		Eventually(func(g Gomega) {
			expectReady(g, recreated)
			ledger := &capsulev1beta2.QuantityLedger{}
			g.Expect(k8sClient.Get(ctx, recreatedLedgerKey, ledger)).To(Succeed())
			g.Expect(ledger.Spec.TargetRef.UID).To(Equal(recreated.GetUID()))
			owner := metav1.GetControllerOf(ledger)
			g.Expect(owner).NotTo(BeNil())
			g.Expect(owner.UID).To(Equal(recreated.GetUID()))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	},
		Entry("CustomQuota", Label("customquota", "namespacedcustomquota"), "CustomQuota"),
		Entry("GlobalCustomQuota", Label("customquota", "globalcustomquota"), "GlobalCustomQuota"),
		Entry("GlobalResourceQuota", Label("globalresourcequota", "resourcequota"), "GlobalResourceQuota"),
	)
})
