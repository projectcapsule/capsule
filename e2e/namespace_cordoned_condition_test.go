// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
)

var _ = Describe("namespace cordoned condition", Label("namespace", "cordoning", "namespace-conditions"), func() {
	const forgedDenial = "namespace conditions prefixed with projectcapsule.dev/ can only be changed by the Capsule controller"

	ctx := context.Background()

	// Two Tenants per spec, so every change can be checked against a Tenant it
	// must not touch.
	tenants := func(name string) (a, b *capsulev1beta2.Tenant) {
		a = &capsulev1beta2.Tenant{Name: name + "-a", Labels: map[string]string{"env": "e2e"}, Spec: capsulev1beta2.TenantSpec{Owners: rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: name + "-a"}}}}
		b = &capsulev1beta2.Tenant{Name: name + "-b", Labels: map[string]string{"env": "e2e"}, Spec: capsulev1beta2.TenantSpec{Owners: rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: name + "-b"}}}}

		for _, tnt := range []*capsulev1beta2.Tenant{a, b} {
			Expect(k8sClient.Create(ctx, tnt)).To(Succeed())
			DeferCleanup(DeleteInBackground, tnt)
			TenantReady(tnt, metav1.ConditionTrue, defaultTimeoutInterval)
		}

		return a, b
	}

	ownedNamespace := func(tnt *capsulev1beta2.Tenant, size uint) *corev1.Namespace {
		ns := NewNamespace("", map[string]string{meta.TenantLabel: tnt.Name})
		NamespaceCreation(ns, tnt.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
		DeferCleanup(DeleteNamespaceInBackground, ctx, ns.Name)
		TenantNamespaceReady(tnt, ns, size)

		return ns
	}

	expectCordoned := func(name string, cordoned bool) corev1.NamespaceCondition {
		want := meta.NewNamespaceCordonedCondition(cordoned)

		var got corev1.NamespaceCondition

		Eventually(func(g Gomega) {
			ns := &corev1.Namespace{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, ns)).To(Succeed())

			found := false

			for _, condition := range ns.Status.Conditions {
				if condition.Type == meta.NamespaceCordonedCondition {
					g.Expect(found).To(BeFalse(), "condition must be reported once")

					found, got = true, condition
				}
			}

			g.Expect(found).To(BeTrue(), "namespace %s must report %s", name, meta.NamespaceCordonedCondition)
			g.Expect(got.Status).To(Equal(want.Status))
			g.Expect(got.Reason).To(Equal(want.Reason))
			g.Expect(got.Message).To(Equal(want.Message))
			g.Expect(got.LastTransitionTime.IsZero()).To(BeFalse())
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		return got
	}

	setCordonedLabel := func(owner rbac.UserSpec, name string, cordoned bool) {
		value := any(nil)
		if cordoned {
			value = meta.ValueTrue
		}

		Expect(PatchNamespace(&corev1.Namespace{Name: name}, ownerClient(owner), map[string]any{
			"metadata": map[string]any{"labels": map[string]any{meta.CordonedLabel: value}},
		})).To(Succeed())
	}

	It("reports owner cordoning on that namespace only", func() {
		a, b := tenants("e2e-ns-cordon-" + rand.String(6))
		first, second, other := ownedNamespace(a, 1), ownedNamespace(a, 2), ownedNamespace(b, 1)

		initial := expectCordoned(first.Name, false)
		sibling := expectCordoned(second.Name, false)
		foreign := expectCordoned(other.Name, false)

		By("cordoning one namespace as its owner")
		setCordonedLabel(a.Spec.Owners[0].UserSpec, first.Name, true)

		cordoned := expectCordoned(first.Name, true)
		Expect(cordoned.LastTransitionTime.Before(&initial.LastTransitionTime)).To(BeFalse())

		By("still enforcing from the label")
		_, err := ownerClient(a.Spec.Owners[0].UserSpec).CoreV1().ConfigMaps(first.Name).Create(ctx, &corev1.ConfigMap{Name: "blocked"}, metav1.CreateOptions{})
		Expect(err).To(MatchError(ContainSubstring("is cordoned")))

		_, err = ownerClient(a.Spec.Owners[0].UserSpec).CoreV1().ConfigMaps(second.Name).Create(ctx, &corev1.ConfigMap{Name: "allowed"}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		By("leaving the sibling and the other Tenant untouched")
		Expect(expectCordoned(second.Name, false).LastTransitionTime).To(Equal(sibling.LastTransitionTime))
		Expect(expectCordoned(other.Name, false).LastTransitionTime).To(Equal(foreign.LastTransitionTime))

		By("uncordoning it again")
		setCordonedLabel(a.Spec.Owners[0].UserSpec, first.Name, false)

		uncordoned := expectCordoned(first.Name, false)
		Expect(uncordoned.LastTransitionTime.Before(&cordoned.LastTransitionTime)).To(BeFalse())
		Expect(expectCordoned(other.Name, false).LastTransitionTime).To(Equal(foreign.LastTransitionTime))
	})

	It("reports Tenant cordoning on every namespace of that Tenant only", func() {
		a, b := tenants("e2e-tnt-cordon-" + rand.String(6))
		first, second, other := ownedNamespace(a, 1), ownedNamespace(a, 2), ownedNamespace(b, 1)
		foreign := expectCordoned(other.Name, false)

		By("cordoning Tenant A")
		UpdateTenantEventually(a, func(tnt *capsulev1beta2.Tenant) { tnt.Spec.Cordoned = true })

		for _, ns := range []*corev1.Namespace{first, second} {
			expectCordoned(ns.Name, true)
		}

		Expect(expectCordoned(other.Name, false).LastTransitionTime).To(Equal(foreign.LastTransitionTime))

		By("uncordoning Tenant A")
		UpdateTenantEventually(a, func(tnt *capsulev1beta2.Tenant) { tnt.Spec.Cordoned = false })

		for _, ns := range []*corev1.Namespace{first, second} {
			expectCordoned(ns.Name, false)
		}

		Expect(expectCordoned(other.Name, false).LastTransitionTime).To(Equal(foreign.LastTransitionTime))
	})

	It("denies writes to the condition from anyone but the controller", func() {
		name := "e2e-ns-forged-" + rand.String(6)
		a, _ := tenants(name)
		ns := ownedNamespace(a, 1)
		published := expectCordoned(ns.Name, false)

		// A user with nothing but Namespace status RBAC, next to cluster admin.
		writer := name + "-status-writer"
		role := &rbacv1.ClusterRole{Name: writer, Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"namespaces/status"}, Verbs: []string{"get", "update", "patch"}}}}
		binding := &rbacv1.ClusterRoleBinding{Name: writer, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: writer}, Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: writer}}}

		for _, obj := range []client.Object{role, binding} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() { ignoreNotFound(k8sClient.Delete(ctx, obj)) })
		}

		statusWriter := impersonationClient(writer, []string{"system:authenticated"})

		statusWrite := func(actor client.Client, mutate func(*corev1.Namespace)) error {
			current := &corev1.Namespace{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: ns.Name}, current); err != nil {
				return err
			}

			mutate(current)

			return actor.Status().Update(ctx, current)
		}

		forge := func(actor client.Client, mutate func(*corev1.Namespace)) {
			Eventually(func(g Gomega) {
				err := statusWrite(actor, mutate)
				if err == nil {
					StopTrying("forged namespace status write was accepted").Now()
				}

				g.Expect(apierrors.IsConflict(err)).To(BeFalse(), "conflicts retry with a fresh read")
				g.Expect(err).To(MatchError(ContainSubstring(forgedDenial)))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}

		flip := func(ns *corev1.Namespace) {
			for i := range ns.Status.Conditions {
				if ns.Status.Conditions[i].Type == meta.NamespaceCordonedCondition {
					ns.Status.Conditions[i] = meta.NewNamespaceCordonedCondition(true)
					ns.Status.Conditions[i].LastTransitionTime = metav1.Now()
				}
			}
		}

		remove := func(ns *corev1.Namespace) {
			kept := ns.Status.Conditions[:0]
			for _, condition := range ns.Status.Conditions {
				if condition.Type != meta.NamespaceCordonedCondition {
					kept = append(kept, condition)
				}
			}

			ns.Status.Conditions = kept
		}

		By("denying a status writer and cluster admin")
		for _, actor := range []client.Client{statusWriter, k8sClient} {
			forge(actor, flip)
			forge(actor, remove)
		}

		Expect(expectCordoned(ns.Name, false).LastTransitionTime).To(Equal(published.LastTransitionTime))

		By("allowing the status writer to report its own condition")
		probe := corev1.NamespaceCondition{Type: "example.com/Probe", Status: corev1.ConditionTrue, Reason: "Probed", Message: "e2e", LastTransitionTime: metav1.Now()}
		Eventually(func() error {
			return statusWrite(statusWriter, func(ns *corev1.Namespace) {
				others := ns.Status.Conditions[:0]
				for _, condition := range ns.Status.Conditions {
					if condition.Type != probe.Type {
						others = append(others, condition)
					}
				}

				ns.Status.Conditions = append(others, probe)
			})
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("keeping it through Capsule's own writes")
		UpdateTenantEventually(a, func(tnt *capsulev1beta2.Tenant) { tnt.Spec.Cordoned = true })
		expectCordoned(ns.Name, true)
		UpdateTenantEventually(a, func(tnt *capsulev1beta2.Tenant) { tnt.Spec.Cordoned = false })
		expectCordoned(ns.Name, false)

		current := GetNamespaceEventually(ns.Name)
		Expect(current.Status.Conditions).To(ContainElement(SatisfyAll(
			HaveField("Type", probe.Type),
			HaveField("Status", probe.Status),
			HaveField("Reason", probe.Reason),
		)))
	})

	It("starts a recreated namespace from its own state", func() {
		a, _ := tenants("e2e-ns-recreate-" + rand.String(6))
		ns := ownedNamespace(a, 1)
		owner := a.Spec.Owners[0].UserSpec

		setCordonedLabel(owner, ns.Name, true)
		expectCordoned(ns.Name, true)

		By("deleting the namespace while it reports cordoning")
		previous := GetNamespaceEventually(ns.Name).UID
		ForceDeleteNamespace(ctx, ns.Name)

		By("recreating it under the same name")
		recreated := NewNamespace(ns.Name, map[string]string{meta.TenantLabel: a.Name})
		NamespaceCreation(recreated, owner, defaultTimeoutInterval).Should(Succeed())
		TenantNamespaceReady(a, recreated, 1)

		Expect(GetNamespaceEventually(ns.Name).UID).NotTo(Equal(previous))
		expectCordoned(ns.Name, false)
	})

	// Moving a namespace takes a Capsule administrator, which is shared
	// configuration, so this runs with the serial config specs.
	Context("moved to another Tenant", Label("config", "administrators"), func() {
		It("follows the new Tenant's cordoning only", func() {
			administrator := rbac.UserSpec{Name: "e2e-namespace-cordoned-condition-admin", Kind: rbac.UserOwner}

			DeferCleanup(func() {
				ModifyCapsuleConfigurationOpts(func(configuration *capsulev1beta2.CapsuleConfiguration) {
					configuration.Spec.Administrators = slices.DeleteFunc(configuration.Spec.Administrators, func(admin rbac.UserSpec) bool {
						return admin.Name == administrator.Name && admin.Kind == administrator.Kind
					})
				})
			})
			ModifyCapsuleConfigurationOpts(func(configuration *capsulev1beta2.CapsuleConfiguration) {
				configuration.Spec.Administrators = append(configuration.Spec.Administrators, administrator)
			})

			a, b := tenants("e2e-ns-move-" + rand.String(6))
			moved, stays, other := ownedNamespace(a, 1), ownedNamespace(a, 2), ownedNamespace(b, 1)
			expectCordoned(moved.Name, false)

			By("moving a namespace of Tenant A to Tenant B as an administrator")
			ref, err := GetTenantOwnerReferenceAsPatch(getTenant(b.Name))
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() error {
				return PatchNamespace(moved, ownerClient(administrator), map[string]any{
					"metadata": map[string]any{
						"labels":          map[string]any{meta.TenantLabel: b.Name},
						"ownerReferences": []map[string]any{ref},
					},
				})
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			// Tenant B provisions it once Tenant A let it go.
			NamespaceIsNotPartOfTenant(a, moved).Should(Succeed())
			TenantNamespaceReady(b, moved, 2)

			By("following Tenant B's cordoning")
			UpdateTenantEventually(b, func(tnt *capsulev1beta2.Tenant) { tnt.Spec.Cordoned = true })
			expectCordoned(moved.Name, true)
			expectCordoned(other.Name, true)

			UpdateTenantEventually(b, func(tnt *capsulev1beta2.Tenant) { tnt.Spec.Cordoned = false })
			released := expectCordoned(moved.Name, false)
			expectCordoned(other.Name, false)

			By("no longer following Tenant A's")
			UpdateTenantEventually(a, func(tnt *capsulev1beta2.Tenant) { tnt.Spec.Cordoned = true })
			expectCordoned(stays.Name, true)

			Consistently(func(g Gomega) {
				ns := &corev1.Namespace{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: moved.Name}, ns)).To(Succeed())
				g.Expect(ns.Labels).NotTo(HaveKey(meta.CordonedLabel))
				g.Expect(ns.Status.Conditions).To(ContainElement(Equal(released)))
			}, 5*time.Second, defaultPollInterval).Should(Succeed())

			UpdateTenantEventually(a, func(tnt *capsulev1beta2.Tenant) { tnt.Spec.Cordoned = false })
			expectCordoned(stays.Name, false)
		})
	})
})
