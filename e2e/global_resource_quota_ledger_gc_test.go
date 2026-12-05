// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	tenantutils "github.com/projectcapsule/capsule/pkg/tenant"
	"github.com/projectcapsule/capsule/pkg/users"
)

var _ = Describe("QuantityLedger garbage collection", Label("resourcequota", "ledger", "managed"), func() {
	const (
		quotaName = "pods"
		denied    = "Labeling resources as controller managed can only be done by the controller or administrators"
	)

	ctx := context.Background()

	newTenant := func(name string) *capsulev1beta2.Tenant {
		return &capsulev1beta2.Tenant{
			Name:   name,
			Labels: map[string]string{"env": "e2e"},
			Spec: capsulev1beta2.TenantSpec{
				Owners: rbac.OwnerListSpec{{Name: name, Kind: rbac.UserOwner}},
				Rules: []*rules.NamespaceRuleBodyTenant{{
					NamespaceRuleBodyNamespace: &rules.NamespaceRuleBodyNamespace{
						Quota: []rules.ResourceQuotaRule{{
							Name: quotaName,
							Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1")},
						}},
					},
				}},
			},
		}
	}

	// The quota of a Tenant rule and its ledger in the controller namespace,
	// once the ledger names the quota as its controller.
	ledgerOf := func(tnt *capsulev1beta2.Tenant) (*capsulev1beta2.GlobalResourceQuota, *capsulev1beta2.QuantityLedger) {
		quota := &capsulev1beta2.GlobalResourceQuota{}
		ledger := &capsulev1beta2.QuantityLedger{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: tenantutils.RuleGlobalResourceQuotaName(tnt, quotaName)}, quota)).To(Succeed())
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ControllerNamespace, Name: quota.GetLedgerName()}, ledger)).To(Succeed())
			owner := metav1.GetControllerOf(ledger)
			g.Expect(owner).NotTo(BeNil())
			g.Expect(owner.Kind).To(Equal("GlobalResourceQuota"))
			g.Expect(owner.Name).To(Equal(quota.Name))
			g.Expect(owner.UID).To(Equal(quota.UID))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		return quota, ledger
	}

	It("garbage collects the ledger of a deleted quota and keeps the ledgers of live quotas protected", func() {
		suffix := rand.String(6)
		tenantA := newTenant("e2e-ledger-gc-a-" + suffix)
		tenantB := newTenant("e2e-ledger-gc-b-" + suffix)
		for _, tnt := range []*capsulev1beta2.Tenant{tenantA, tenantB} {
			EventuallyCreation(func() error {
				tnt.ResourceVersion = ""

				return k8sClient.Create(ctx, tnt)
			}).Should(Succeed())
			DeferCleanup(DeleteInBackground, tnt)
			TenantReadyTrue(tnt)
		}

		quotaA, ledgerA := ledgerOf(tenantA)
		_, ledgerB := ledgerOf(tenantB)

		By("denying the deletion of a live quota's ledger to a cluster administrator who is not a Capsule administrator")
		Expect(k8sClient.Delete(ctx, ledgerB.DeepCopy(), client.DryRunAll)).To(MatchError(ContainSubstring(denied)))

		By("denying the garbage collector anything but deletion")
		gc := impersonationClient(
			serviceaccount.MakeUsername(metav1.NamespaceSystem, "generic-garbage-collector"),
			users.ServiceAccountGroups(metav1.NamespaceSystem),
		)
		Eventually(func(g Gomega) {
			current := &capsulev1beta2.QuantityLedger{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ledgerB), current)).To(Succeed())
			current.OwnerReferences = nil
			err := gc.Update(ctx, current, client.DryRunAll)
			if err == nil {
				StopTrying("the garbage collector updated a managed ledger").Now()
			}
			g.Expect(apierrors.IsConflict(err)).To(BeFalse(), "retry the update on a fresh read")
			g.Expect(err).To(MatchError(ContainSubstring(denied)))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("deleting tenant A")
		DeleteInBackground(tenantA)
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(quotaA), &capsulev1beta2.GlobalResourceQuota{})
		}, defaultTimeoutInterval, defaultPollInterval).Should(Satisfy(apierrors.IsNotFound))

		By("letting the garbage collector delete tenant A's ledger")
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(ledgerA), &capsulev1beta2.QuantityLedger{})
		}, defaultTimeoutInterval, defaultPollInterval).Should(Satisfy(apierrors.IsNotFound),
			"the ledger of a deleted GlobalResourceQuota must be garbage collected")

		By("keeping tenant B's ledger")
		current := &capsulev1beta2.QuantityLedger{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ledgerB), current)).To(Succeed())
		Expect(current.UID).To(Equal(ledgerB.UID))
		Expect(current.DeletionTimestamp).To(BeNil())
	})
})
