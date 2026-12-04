// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	"github.com/projectcapsule/capsule/pkg/api/rules"
)

var _ = Describe("Storage class shutdown policies", Label("tenant", "rules", "storage", "storage-class-shutdown"), func() {
	for _, family := range []string{"storage", "attributes"} {
		It("allows stopping workloads after tightening "+family+" class rules", func() {
			ctx := context.Background()
			prefix := "e2e-stop-" + rand.String(6)
			forbidden := prefix + "-forbidden"
			makeTenant := func(suffix string) *capsule.Tenant {
				tnt := &capsule.Tenant{Name: prefix + suffix, Labels: map[string]string{"env": "e2e"}, Spec: capsule.TenantSpec{Owners: rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: prefix + suffix}}}}
				Expect(k8sClient.Create(ctx, tnt)).To(Succeed())
				DeferCleanup(DeleteInBackground, tnt)
				TenantReady(tnt, metav1.ConditionTrue, defaultTimeoutInterval)
				return tnt
			}
			a, b := makeTenant("-a"), makeTenant("-b")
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
				waitWorkloadClassProfile(ctx, ns, func(g Gomega, bodies []*rules.NamespaceRuleBodyNamespace) { g.Expect(bodies).To(BeEmpty()) })
				return ns
			}
			selected, open, other := makeNS(a, true), makeNS(a, false), makeNS(b, true)
			type fixture struct {
				actor    client.Client
				obj      *unstructured.Unstructured
				selected bool
			}
			var fixtures []fixture
			makeWorkload := func(ns *corev1.Namespace, kind string) *unstructured.Unstructured {
				claim := corev1.PersistentVolumeClaimSpec{StorageClassName: new(""), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}}
				if family == "storage" {
					claim.StorageClassName = &forbidden
				} else {
					claim.VolumeAttributesClassName = &forbidden
				}
				name := strings.ToLower(kind)
				template := corev1.PodTemplateSpec{Labels: map[string]string{"app": name, "env": "e2e"}, Spec: corev1.PodSpec{SecurityContext: nobodyPodSecurityContext(), Containers: []corev1.Container{{Name: "db", Image: "registry.k8s.io/pause:3.10", SecurityContext: restrictedContainerSecurityContext()}}}}
				metadata := metav1.ObjectMeta{Name: name, Namespace: ns.Name, Labels: map[string]string{"env": "e2e"}}
				var typed client.Object
				if kind == "StatefulSet" {
					typed = &appsv1.StatefulSet{APIVersion: "apps/v1", Kind: kind, ObjectMeta: metadata, Spec: appsv1.StatefulSetSpec{Replicas: new(int32(1)), ServiceName: name, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}, Template: template, VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{Name: "data", Spec: claim}}}}
				} else {
					template.Spec.RestartPolicy = corev1.RestartPolicyNever
					template.Spec.Volumes = []corev1.Volume{{Name: "data", Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: claim}}}}
					job := batchv1.JobSpec{Template: template}
					if kind == "CronJob" {
						typed = &batchv1.CronJob{APIVersion: "batch/v1", Kind: kind, ObjectMeta: metadata, Spec: batchv1.CronJobSpec{Schedule: "0 0 1 1 *", Suspend: new(false), JobTemplate: batchv1.JobTemplateSpec{Spec: job}}}
					} else {
						job.Suspend = new(false)
						typed = &batchv1.Job{APIVersion: "batch/v1", Kind: kind, ObjectMeta: metadata, Spec: job}
					}
				}
				value, err := runtime.DefaultUnstructuredConverter.ToUnstructured(typed)
				Expect(err).NotTo(HaveOccurred())
				return &unstructured.Unstructured{Object: value}
			}
			for _, scope := range []struct {
				ns       *corev1.Namespace
				actor    client.Client
				selected bool
			}{{selected, ownerA, true}, {open, ownerA, false}, {other, ownerB, false}} {
				for _, kind := range []string{"StatefulSet", "CronJob", "Job"} {
					value := makeWorkload(scope.ns, kind)
					Expect(scope.actor.Create(ctx, value)).To(Succeed())
					fixtures = append(fixtures, fixture{scope.actor, value, scope.selected})
				}
			}
			By("tightening only tenant A's selected namespace profile")
			body := &rules.NamespaceRuleBodyNamespace{Audience: []rules.Audience{{Kind: rules.AudienceKindCustom, Name: string(rules.CustomAudienceTenantOwner)}}, Enforce: &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeDeny}}
			matches := []rules.ClassMatch{{Exact: []string{forbidden}}}
			if family == "storage" {
				body.Enforce.Storage.Classes.Storage = matches
			} else {
				body.Enforce.Storage.Classes.Attributes = matches
			}
			Eventually(func() error {
				current := &capsule.Tenant{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(a), current); err != nil {
					return err
				}
				current.Spec.Rules = []*rules.NamespaceRuleBodyTenant{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"profile": prefix}}, NamespaceRuleBodyNamespace: body.DeepCopy()}}
				return k8sClient.Update(ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			waitWorkloadClassProfile(ctx, selected, func(g Gomega, bodies []*rules.NamespaceRuleBodyNamespace) {
				g.Expect(bodies).To(HaveLen(1))
				g.Expect(bodies[0].Enforce).To(Equal(body.Enforce))
			})
			for _, ns := range []*corev1.Namespace{open, other} {
				waitWorkloadClassProfile(ctx, ns, func(g Gomega, bodies []*rules.NamespaceRuleBodyNamespace) { g.Expect(bodies).To(BeEmpty()) })
			}
			setStopped := func(obj *unstructured.Unstructured, stop bool) {
				if obj.GetKind() == "StatefulSet" {
					replicas := int64(1)
					if stop {
						replicas = 0
					}
					Expect(unstructured.SetNestedField(obj.Object, replicas, "spec", "replicas")).To(Succeed())
				} else {
					Expect(unstructured.SetNestedField(obj.Object, stop, "spec", "suspend")).To(Succeed())
				}
			}
			assertStopped := func(value fixture) {
				Eventually(func(g Gomega) {
					current := value.obj.DeepCopy()
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(current), current)).To(Succeed())
					if current.GetKind() == "StatefulSet" {
						replicas, _, err := unstructured.NestedInt64(current.Object, "spec", "replicas")
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(replicas).To(BeZero())
					} else {
						suspend, _, err := unstructured.NestedBool(current.Object, "spec", "suspend")
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(suspend).To(BeTrue())
					}
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
			for _, value := range fixtures {
				if value.selected && value.obj.GetKind() != "Job" {
					By("rejecting a template change bundled with shutdown of " + value.obj.GetKind())
					Eventually(func(g Gomega) {
						current := value.obj.DeepCopy()
						g.Expect(value.actor.Get(ctx, client.ObjectKeyFromObject(current), current)).To(Succeed())
						setStopped(current, true)
						path := []string{"spec", "template", "metadata", "annotations"}
						if current.GetKind() == "CronJob" {
							path = []string{"spec", "jobTemplate", "spec", "template", "metadata", "annotations"}
						}
						g.Expect(unstructured.SetNestedStringMap(current.Object, map[string]string{"revision": "changed"}, path...)).To(Succeed())
						err := value.actor.Update(ctx, current)
						if err == nil {
							Fail("a template change bypassed storage class rules during shutdown")
						}
						g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
						g.Expect(err.Error()).To(ContainSubstring("denied by namespace rule"))
					}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
				}
				By("allowing the owner to stop " + value.obj.GetKind() + " without changing templates")
				Eventually(func() error {
					current := value.obj.DeepCopy()
					if err := value.actor.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
						return err
					}
					setStopped(current, true)
					return value.actor.Update(ctx, current)
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
				assertStopped(value)
				By("checking the profile when resuming " + value.obj.GetKind())
				Eventually(func(g Gomega) {
					current := value.obj.DeepCopy()
					g.Expect(value.actor.Get(ctx, client.ObjectKeyFromObject(current), current)).To(Succeed())
					setStopped(current, false)
					err := value.actor.Update(ctx, current)
					if value.selected {
						if err == nil {
							Fail("a forbidden workload resumed after shutdown")
						}
						g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
						g.Expect(err.Error()).To(ContainSubstring("denied by namespace rule"))
					} else {
						g.Expect(err).To(Succeed())
					}
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
				if value.selected {
					assertStopped(value)
				}
			}
			By("preserving authorization when the shutdown shortcut is used")
			cross := fixtures[len(fixtures)-1].obj
			Eventually(func(g Gomega) {
				current := cross.DeepCopy()
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(current), current)).To(Succeed())
				setStopped(current, true)
				err := ownerA.Update(ctx, current)
				if err == nil {
					Fail("an owner stopped another tenant's workload")
				}
				g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
				g.Expect(err.Error()).To(ContainSubstring("cannot update resource"))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Eventually(func(g Gomega) {
				current := cross.DeepCopy()
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(current), current)).To(Succeed())
				suspend, _, err := unstructured.NestedBool(current.Object, "spec", "suspend")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(suspend).To(BeFalse())
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		})
	}
})
