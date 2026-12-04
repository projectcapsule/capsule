// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	"github.com/projectcapsule/capsule/pkg/api/rules"
)

var _ = Describe("StorageClass namespace profiles", Label("tenant", "rules", "storage", "storageclass", "storage-class-rules", "mutation"), func() {
	It("enforces and mutates claims and templates across namespace profiles and tenants", func() {
		ctx := context.Background()
		prefix := "e2e-sc-" + rand.String(6)
		gold, silver, bronze := prefix+"-gold", prefix+"-silver", prefix+"-bronze"
		for _, name := range []string{gold, silver, bronze} {
			tier := "internal"
			if name == gold {
				tier = "customer"
			}
			class := &storagev1.StorageClass{Name: name, Labels: map[string]string{"env": "e2e", "class-profile": prefix, "tier": tier}, Provisioner: "kubernetes.io/no-provisioner", VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer)}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(DeleteInBackground, class)
		}
		allow := &rules.NamespaceRuleBodyTenant{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"storage-profile": prefix}}, NamespaceRuleBodyNamespace: &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeAllow, Storage: rules.NamespaceRuleEnforceStorageBody{Classes: rules.StorageClassEnforcement{Storage: []rules.ClassMatch{{Exact: []string{silver}}, {Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"class-profile": prefix, "tier": "customer"}}}}}}}}}
		defaults := &rules.NamespaceRuleBodyTenant{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"storage-default": prefix}}, NamespaceRuleBodyNamespace: &rules.NamespaceRuleBodyNamespace{Mutate: []rules.NamespaceRuleMutation{{Action: rules.MutationActionReplace, Storage: rules.StorageMutation{Classes: rules.StorageClassMutation{Storage: gold}}}}}}
		newTenant := func(name string, profiles ...*rules.NamespaceRuleBodyTenant) *capsule.Tenant {
			t := &capsule.Tenant{Name: prefix + "-" + name, Labels: map[string]string{"env": "e2e"}, Spec: capsule.TenantSpec{Owners: rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: prefix + "-" + name}}, Rules: profiles}}
			Expect(k8sClient.Create(ctx, t)).To(Succeed())
			DeferCleanup(DeleteInBackground, t)
			TenantReady(t, metav1.ConditionTrue, defaultTimeoutInterval)
			return t
		}
		a := newTenant("a", allow, defaults)
		b := newTenant("b", &rules.NamespaceRuleBodyTenant{NamespaceRuleBodyNamespace: &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeAllow, Storage: rules.NamespaceRuleEnforceStorageBody{Classes: rules.StorageClassEnforcement{Storage: []rules.ClassMatch{{Exact: []string{silver}}}}}}}})
		ownerA := impersonationClient(a.Spec.Owners[0].Name, withDefaultGroups(nil))
		ownerB := impersonationClient(b.Spec.Owners[0].Name, withDefaultGroups(nil))
		newNS := func(t *capsule.Tenant, selected, defaulted bool) *corev1.Namespace {
			labels := map[string]string{meta.TenantLabel: t.Name}
			if selected {
				labels["storage-profile"] = prefix
			}
			if defaulted {
				labels["storage-default"] = prefix
			}
			ns := NewNamespace("", labels)
			NamespaceCreation(ns, t.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			NamespaceIsPartOfTenant(t, ns).Should(Succeed())
			DeferCleanup(DeleteNamespaceInBackground, ctx, ns.Name)
			return ns
		}
		restricted, defaulted, open, other := newNS(a, true, false), newNS(a, true, true), newNS(a, false, false), newNS(b, false, false)
		ready := func(ns *corev1.Namespace, count int, assigned string) {
			Eventually(func(g Gomega) {
				status := &capsule.RuleStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: meta.NameForManagedRuleStatus()}, status)).To(Succeed())
				g.Expect(status.Status.ObservedGeneration).To(Equal(status.Generation))
				condition := status.Status.Conditions.GetConditionByType(meta.ReadyCondition)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(status.Status.Rules).To(HaveLen(count))
				names := []string{}
				for _, body := range status.Status.Rules {
					for _, m := range body.Mutate {
						if m.Storage.Classes.Storage != "" {
							names = append(names, m.Storage.Classes.Storage)
						}
					}
				}
				if assigned != "" {
					g.Expect(names).To(Equal([]string{assigned}))
				} else {
					g.Expect(names).To(BeEmpty())
				}
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
		ready(restricted, 1, "")
		ready(defaulted, 2, gold)
		ready(open, 0, "")
		ready(other, 1, "")
		claim := func(ns *corev1.Namespace, class *string) *corev1.PersistentVolumeClaim {
			return &corev1.PersistentVolumeClaim{Name: "data-" + rand.String(6), Namespace: ns.Name, Labels: map[string]string{"env": "e2e"}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: class, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}}}
		}
		admit := func(actor client.Client, obj *corev1.PersistentVolumeClaim, want string) {
			EventuallyCreation(func() error { return actor.Create(ctx, obj.DeepCopy()) }).Should(Succeed())
			Eventually(func(g Gomega) {
				stored := &corev1.PersistentVolumeClaim{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), stored)).To(Succeed())
				g.Expect(stored.Spec.StorageClassName).NotTo(BeNil())
				g.Expect(*stored.Spec.StorageClassName).To(Equal(want))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
		reject := func(actor client.Client, obj *corev1.PersistentVolumeClaim, reason string) {
			Eventually(func(g Gomega) {
				err := actor.Create(ctx, obj.DeepCopy())
				Expect(err).To(HaveOccurred(), "a forbidden claim must never persist")
				g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
				g.Expect(err.Error()).To(ContainSubstring(reason))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), &corev1.PersistentVolumeClaim{}))).To(BeTrue())
		}
		By("selecting independent namespace profiles and Tenant policies")
		admit(ownerA, claim(restricted, new(gold)), gold)
		admit(ownerA, claim(restricted, new(silver)), silver)
		reject(ownerA, claim(restricted, new(bronze)), "storage class")
		admit(ownerA, claim(open, new(bronze)), bronze)
		admit(ownerB, claim(other, new(silver)), silver)
		reject(ownerB, claim(other, new(gold)), "storage class")
		By("assigning a namespace StorageClass and validating the result")
		admit(ownerA, claim(defaulted, nil), gold)
		admit(ownerA, claim(defaulted, new(bronze)), gold)
		admit(ownerA, claim(restricted, new("")), "")
		dry := claim(defaulted, nil)
		Expect(ownerA.Create(ctx, dry, client.DryRunAll)).To(Succeed())
		Expect(dry.Spec.StorageClassName).To(Equal(new(gold)))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(dry), &corev1.PersistentVolumeClaim{}))).To(BeTrue())
		By("checking legacy annotations and embedded claim templates under the requester identity")
		annotated := claim(restricted, nil)
		annotated.Annotations = map[string]string{corev1.BetaStorageClassAnnotation: bronze}
		reject(ownerA, annotated, "storage class")
		template := claim(restricted, new(bronze))
		template.Name = "data"
		template.Namespace = ""
		set := &appsv1.StatefulSet{Name: "database-" + rand.String(5), Namespace: restricted.Name, Labels: map[string]string{"env": "e2e"}, Spec: appsv1.StatefulSetSpec{Replicas: new(int32(0)), ServiceName: "database", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "database"}}, Template: corev1.PodTemplateSpec{Labels: map[string]string{"app": "database"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "database", Image: "registry.k8s.io/pause:3.10"}}}}, VolumeClaimTemplates: []corev1.PersistentVolumeClaim{*template}}}
		err := ownerA.Create(ctx, set.DeepCopy())
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsForbidden(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("storageClassName"))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(set), &appsv1.StatefulSet{}))).To(BeTrue())
		set.Spec.VolumeClaimTemplates[0].Spec.StorageClassName = new(gold)
		Expect(ownerA.Create(ctx, set)).To(Succeed())
		storedSet := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(set), storedSet)).To(Succeed())
		Expect(storedSet.Spec.VolumeClaimTemplates[0].Spec.StorageClassName).To(Equal(new(gold)))
		By("observing live class labels without cached authorization results")
		Eventually(func() error {
			class := &storagev1.StorageClass{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: gold}, class); err != nil {
				return err
			}
			class.Labels["tier"] = "internal"
			return k8sClient.Update(ctx, class)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		reject(ownerA, claim(restricted, new(gold)), "storage class")
		Eventually(func() error {
			class := &storagev1.StorageClass{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: gold}, class); err != nil {
				return err
			}
			class.Labels["tier"] = "customer"
			return k8sClient.Update(ctx, class)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		admit(ownerA, claim(restricted, new(gold)), gold)
		By("preserving legacy Tenant restrictions as an additional boundary")
		Eventually(func() error {
			current := &capsule.Tenant{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(a), current); err != nil {
				return err
			}
			current.Spec.StorageClasses = &api.DefaultAllowedListSpec{Exact: []string{gold}}
			return k8sClient.Update(ctx, current)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		reject(ownerA, claim(restricted, new(silver)), fmt.Sprintf("Storage Class %s is forbidden", silver))
		By("giving selected namespace mutations precedence over the legacy default")
		Eventually(func() error {
			current := &capsule.Tenant{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(a), current); err != nil {
				return err
			}
			current.Spec.StorageClasses.Default = silver
			return k8sClient.Update(ctx, current)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		admit(ownerA, claim(defaulted, nil), gold)
		admit(ownerA, claim(open, nil), silver)
		By("returning to the legacy default after removing the last namespace class mutation")
		Eventually(func() error {
			current := &capsule.Tenant{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(a), current); err != nil {
				return err
			}
			current.Spec.Rules = current.Spec.Rules[:1]
			return k8sClient.Update(ctx, current)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		ready(defaulted, 1, "")
		admit(ownerA, claim(defaulted, nil), silver)
		admit(ownerA, claim(open, nil), silver)
		Eventually(func() error {
			current := &capsule.Tenant{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(a), current); err != nil {
				return err
			}
			current.Spec.StorageClasses = nil
			return k8sClient.Update(ctx, current)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		By("publishing changed class policies before checking a new decision")
		Eventually(func() error {
			current := &capsule.Tenant{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(a), current); err != nil {
				return err
			}
			current.Spec.Rules[0].Enforce.Storage.Classes.Storage[0].Exact = []string{silver, bronze}
			return k8sClient.Update(ctx, current)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			status := &capsule.RuleStatus{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: restricted.Name, Name: meta.NameForManagedRuleStatus()}, status)).To(Succeed())
			g.Expect(status.Status.ObservedGeneration).To(Equal(status.Generation))
			g.Expect(status.Status.Rules).To(HaveLen(1))
			g.Expect(status.Status.Rules[0].Enforce.Storage.Classes.Storage[0].Exact).To(ContainElement(bronze))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		admit(ownerA, claim(restricted, new(bronze)), bronze)
		By("reselecting namespaces as an administrator and preserving tenant-owner isolation")
		Eventually(func() error {
			ns := &corev1.Namespace{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(restricted), ns); err != nil {
				return err
			}
			delete(ns.Labels, "storage-profile")
			return k8sClient.Update(ctx, ns)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		ready(restricted, 0, "")
		admit(ownerA, claim(restricted, new(bronze)), bronze)
		cross := claim(other, new(silver))
		err = ownerA.Create(ctx, cross)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), fmt.Sprintf("expected tenant isolation, got %v", err))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(cross), &corev1.PersistentVolumeClaim{}))).To(BeTrue())
	})
})
