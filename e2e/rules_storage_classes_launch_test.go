// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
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

var _ = Describe("Claim class launch policies", Label("tenant", "rules", "storage", "storage-class-launch"), func() {
	for _, family := range []string{"storage", "attributes"} {
		It("enforces "+family+" classes when an owner launches unchanged templates", func() {
			ctx := context.Background()
			prefix := "e2e-launch-" + rand.String(6)
			forbidden := prefix + "-forbidden"
			body := &rules.NamespaceRuleBodyNamespace{
				Audience: []rules.Audience{{Kind: rules.AudienceKindCustom, Name: string(rules.CustomAudienceTenantOwner)}},
				Enforce:  &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeDeny, Conditions: []rules.AdmissionCondition{{Expression: "object.spec.replicas > 0"}}},
			}
			matches := []rules.ClassMatch{{Exact: []string{forbidden}}}
			if family == "storage" {
				body.Enforce.Storage.Classes.Storage = matches
			} else {
				body.Enforce.Storage.Classes.Attributes = matches
			}
			makeTenant := func(suffix string, profiles ...*rules.NamespaceRuleBodyTenant) *capsule.Tenant {
				tnt := &capsule.Tenant{Name: prefix + suffix, Labels: map[string]string{"env": "e2e"}, Spec: capsule.TenantSpec{Owners: rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: prefix + suffix}}, Rules: profiles}}
				Expect(k8sClient.Create(ctx, tnt)).To(Succeed())
				DeferCleanup(DeleteInBackground, tnt)
				TenantReady(tnt, metav1.ConditionTrue, defaultTimeoutInterval)
				return tnt
			}
			a := makeTenant("-a", &rules.NamespaceRuleBodyTenant{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": prefix}}, NamespaceRuleBodyNamespace: body})
			b := makeTenant("-b")
			ownerA := impersonationClient(a.Name, withDefaultGroups(nil))
			ownerB := impersonationClient(b.Name, withDefaultGroups(nil))
			makeNS := func(tnt *capsule.Tenant, selected bool) *corev1.Namespace {
				labels := map[string]string{meta.TenantLabel: tnt.Name}
				if selected {
					labels["profile"] = prefix
				}
				ns := NewNamespace("", labels)
				NamespaceCreation(ns, tnt.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
				NamespaceIsPartOfTenant(tnt, ns).Should(Succeed())
				DeferCleanup(DeleteNamespaceInBackground, ctx, ns.Name)
				waitWorkloadClassProfile(ctx, ns, func(g Gomega, bodies []*rules.NamespaceRuleBodyNamespace) {
					if selected {
						g.Expect(bodies).To(HaveLen(1))
					} else {
						g.Expect(bodies).To(BeEmpty())
					}
				})
				return ns
			}
			selected, open, other := makeNS(a, true), makeNS(a, false), makeNS(b, false)
			makeSet := func(ns *corev1.Namespace, name string) *appsv1.StatefulSet {
				claim := corev1.PersistentVolumeClaim{Name: "data", Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: new(""), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}}}
				if family == "storage" {
					claim.Spec.StorageClassName = &forbidden
				} else {
					claim.Spec.VolumeAttributesClassName = &forbidden
				}
				return &appsv1.StatefulSet{Name: name, Namespace: ns.Name, Labels: map[string]string{"env": "e2e"}, Spec: appsv1.StatefulSetSpec{Replicas: new(int32(0)), ServiceName: "database", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}, Template: corev1.PodTemplateSpec{Labels: map[string]string{"app": name}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "db", Image: "registry.k8s.io/pause:3.10"}}}}, VolumeClaimTemplates: []corev1.PersistentVolumeClaim{claim}}}
			}
			assertReplicas := func(set *appsv1.StatefulSet, want int32) {
				Eventually(func(g Gomega) {
					current := &appsv1.StatefulSet{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(set), current)).To(Succeed())
					g.Expect(current.Spec.Replicas).To(Equal(new(want)))
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
			scale := func(actor client.Client, set *appsv1.StatefulSet, replicas int32, denied bool) {
				Eventually(func(g Gomega) {
					current := &appsv1.StatefulSet{}
					g.Expect(actor.Get(ctx, client.ObjectKeyFromObject(set), current)).To(Succeed())
					value := &autoscalingv1.Scale{}
					g.Expect(actor.SubResource("scale").Get(ctx, current, value)).To(Succeed())
					value.Spec.Replicas = replicas
					err := actor.SubResource("scale").Update(ctx, current, client.WithSubResourceBody(value))
					if !denied {
						g.Expect(err).To(Succeed())
						return
					}
					if err == nil {
						Fail("a forbidden scale-up succeeded")
					}
					g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
					g.Expect(err.Error()).To(ContainSubstring("denied by namespace rule"))
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
			By("allowing the owner to create a paused workload under a replica condition")
			set := makeSet(selected, "database")
			Expect(ownerA.Create(ctx, set)).To(Succeed())
			By("rejecting a full update that starts the same claim template")
			Eventually(func(g Gomega) {
				current := &appsv1.StatefulSet{}
				g.Expect(ownerA.Get(ctx, client.ObjectKeyFromObject(set), current)).To(Succeed())
				current.Spec.Replicas = new(int32(1))
				err := ownerA.Update(ctx, current)
				if err == nil {
					Fail("a forbidden replica update succeeded")
				}
				g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
				g.Expect(err.Error()).To(ContainSubstring("denied by namespace rule"))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			scale(ownerA, set, 1, true)
			assertReplicas(set, 0)
			claims := &corev1.PersistentVolumeClaimList{}
			Expect(k8sClient.List(ctx, claims, client.InNamespace(selected.Name))).To(Succeed())
			Expect(claims.Items).To(BeEmpty())
			By("keeping administrator launches outside the audience and permitting owner scale-down")
			scale(k8sClient, set, 1, false)
			assertReplicas(set, 1)
			scale(ownerA, set, 0, false)
			assertReplicas(set, 0)
			By("respecting a non-selected profile and the other tenant")
			for _, fixture := range []struct {
				ns    *corev1.Namespace
				actor client.Client
			}{{open, ownerA}, {other, ownerB}} {
				value := makeSet(fixture.ns, "unrestricted")
				Expect(fixture.actor.Create(ctx, value)).To(Succeed())
				scale(fixture.actor, value, 1, false)
				assertReplicas(value, 1)
			}
			By("preserving cross-tenant authorization")
			cross := makeSet(other, "cross")
			Expect(apierrors.IsForbidden(ownerA.Create(ctx, cross))).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(cross), &appsv1.StatefulSet{}))).To(BeTrue())
		})
	}

	It("uses current namespace defaults while RuleStatus is pending", Label("storage-class-rules", "mutation"), func() {
		ctx := context.Background()
		prefix := "e2e-pending-" + rand.String(6)
		legacy, profile := prefix+"-legacy", prefix+"-profile"
		for _, name := range []string{legacy, profile} {
			value := &storagev1.StorageClass{Name: name, Labels: map[string]string{"env": "e2e"}, Provisioner: "kubernetes.io/no-provisioner", VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer)}
			Expect(k8sClient.Create(ctx, value)).To(Succeed())
			DeferCleanup(DeleteInBackground, value)
		}
		// Merge keeps a native default. Choose the oldest existing default to
		// exercise that precedence without changing cluster-wide class settings.
		classes := &storagev1.StorageClassList{}
		Expect(k8sClient.List(ctx, classes)).To(Succeed())
		var native *storagev1.StorageClass
		for i := range classes.Items {
			value := &classes.Items[i]
			if value.Annotations["storageclass.kubernetes.io/is-default-class"] != "true" && value.Annotations["storageclass.beta.kubernetes.io/is-default-class"] != "true" {
				continue
			}
			if native == nil || value.CreationTimestamp.Before(&native.CreationTimestamp) {
				native = value
			}
		}
		tnt := &capsule.Tenant{Name: prefix, Labels: map[string]string{"env": "e2e"}, Spec: capsule.TenantSpec{Owners: rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: prefix}}, StorageClasses: &api.DefaultAllowedListSpec{Default: legacy, Exact: []string{profile}}, Rules: []*rules.NamespaceRuleBodyTenant{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": prefix}}, NamespaceRuleBodyNamespace: &rules.NamespaceRuleBodyNamespace{Mutate: []rules.NamespaceRuleMutation{{Action: rules.MutationActionMerge, Storage: rules.StorageMutation{Classes: rules.StorageClassMutation{Storage: profile}}}}}}}}}
		if native != nil {
			tnt.Spec.StorageClasses.Exact = append(tnt.Spec.StorageClasses.Exact, native.Name)
		}
		Expect(k8sClient.Create(ctx, tnt)).To(Succeed())
		DeferCleanup(DeleteInBackground, tnt)
		TenantReady(tnt, metav1.ConditionTrue, defaultTimeoutInterval)
		owner := impersonationClient(tnt.Name, withDefaultGroups(nil))
		for _, selected := range []bool{true, false} {
			labels := map[string]string{meta.TenantLabel: tnt.Name}
			if selected {
				labels["profile"] = prefix
			}
			ns := NewNamespace("", labels)
			NamespaceCreation(ns, tnt.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			NamespaceIsPartOfTenant(tnt, ns).Should(Succeed())
			DeferCleanup(DeleteNamespaceInBackground, ctx, ns.Name)
			waitWorkloadClassProfile(ctx, ns, func(g Gomega, bodies []*rules.NamespaceRuleBodyNamespace) {
				if selected {
					g.Expect(bodies).To(HaveLen(1))
				} else {
					g.Expect(bodies).To(BeEmpty())
				}
			})
			key := client.ObjectKey{Namespace: ns.Name, Name: meta.NameForManagedRuleStatus()}
			// Status-only updates do not trigger the generation predicate. This holds
			// the same pending state admission can see during normal reconciliation.
			Eventually(func() error {
				value := &capsule.RuleStatus{}
				if err := k8sClient.Get(ctx, key, value); err != nil {
					return err
				}
				value.Status.ObservedGeneration = value.Generation - 1
				value.Status.Rules = nil
				return k8sClient.Status().Update(ctx, value)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			value := &corev1.PersistentVolumeClaim{Name: "data", Namespace: ns.Name, Labels: map[string]string{"env": "e2e"}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}}}
			if native != nil {
				value.Spec.StorageClassName = new(native.Name)
			}
			Expect(owner.Create(ctx, value)).To(Succeed())
			want := legacy
			if selected {
				want = profile
				if native != nil {
					want = native.Name
				}
			}
			Eventually(func(g Gomega) {
				stored := &corev1.PersistentVolumeClaim{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(value), stored)).To(Succeed())
				g.Expect(stored.Spec.StorageClassName).To(Equal(new(want)))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			pending := &capsule.RuleStatus{}
			Expect(k8sClient.Get(ctx, key, pending)).To(Succeed())
			Expect(pending.Status.ObservedGeneration).NotTo(Equal(pending.Generation), "the test must exercise a pending profile")
			invalid := value.DeepCopy()
			invalid.Name = "forbidden"
			invalid.ResourceVersion = ""
			invalid.Spec.StorageClassName = new(prefix + "-forbidden")
			err := owner.Create(ctx, invalid)
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring("Storage Class"))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(invalid), &corev1.PersistentVolumeClaim{}))).To(BeTrue())
		}
	})
})
