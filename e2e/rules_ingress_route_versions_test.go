// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
)

func hostnameVersionRoute(version, namespace string, hosts ...string) *unstructured.Unstructured {
	spec := map[string]any{"rules": []any{map[string]any{"backendRefs": []any{map[string]any{"name": "app", "port": int64(8080)}}}}}
	if len(hosts) > 0 {
		values := make([]any, len(hosts))
		for i, host := range hosts {
			values[i] = host
		}
		spec["hostnames"] = values
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "gateway.networking.k8s.io/" + version, "kind": "HTTPRoute", "metadata": map[string]any{"name": "route-" + rand.String(7), "namespace": namespace, "labels": map[string]any{"env": "e2e"}}, "spec": spec}}
}

func waitHostnameVersionProfile(f *ingressProfileFixture, ns *corev1.Namespace, host string, action rules.ActionType) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		status := &capsule.RuleStatus{}
		g.Expect(k8sClient.Get(f.ctx, client.ObjectKey{Namespace: ns.Name, Name: meta.NameForManagedRuleStatus()}, status)).To(Succeed())
		g.Expect(status.Status.ObservedGeneration).To(Equal(status.Generation))
		g.Expect(meta.IsStatusConditionTrue(status.Status.Conditions, meta.ReadyCondition)).To(BeTrue())
		found := false
		for _, body := range status.Status.Rules {
			if body.Enforce != nil && len(body.Enforce.Ingress.Hostnames) > 0 {
				found = true
				g.Expect(body.Enforce.Action).To(Equal(action))
				g.Expect(body.Enforce.Ingress.Hostnames[0].Exact).To(ContainElement(host))
			}
		}
		g.Expect(found).To(Equal(host != ""))
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
}

func createHostnameVersionRoute(f *ingressProfileFixture, actor int, obj *unstructured.Unstructured) *unstructured.Unstructured {
	GinkgoHelper()
	EventuallyCreation(func() error { return f.actors[actor].Create(f.ctx, obj) }).Should(Succeed())
	canonical := hostnameVersionRoute("v1", obj.GetNamespace())
	canonical.SetName(obj.GetName())
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(canonical), canonical)).To(Succeed())
		g.Expect(canonical.GetUID()).To(Equal(obj.GetUID()))
		actual, _, err := unstructured.NestedStringSlice(canonical.Object, "spec", "hostnames")
		g.Expect(err).NotTo(HaveOccurred())
		expected, _, err := unstructured.NestedStringSlice(obj.Object, "spec", "hostnames")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(actual).To(Equal(expected))
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	return canonical
}

func denyHostnameVersionCreate(f *ingressProfileFixture, obj *unstructured.Unstructured, reason string) {
	GinkgoHelper()
	err := f.actors[0].Create(f.ctx, obj)
	Expect(err).To(HaveOccurred())
	Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
	Expect(err.Error()).To(ContainSubstring(reason))
	Expect(apierrors.IsNotFound(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(obj), obj))).To(BeTrue(), "denied route must not persist")
}

func denyHostnameVersionUpdate(f *ingressProfileFixture, version string, obj *unstructured.Unstructured, hosts []string, reason string) {
	GinkgoHelper()
	original, _, err := unstructured.NestedStringSlice(obj.Object, "spec", "hostnames")
	Expect(err).NotTo(HaveOccurred())
	Eventually(func() error {
		current := hostnameVersionRoute(version, obj.GetNamespace())
		current.SetName(obj.GetName())
		if err := f.actors[0].Get(f.ctx, client.ObjectKeyFromObject(current), current); err != nil {
			return err
		}
		unstructured.RemoveNestedField(current.Object, "spec", "hostnames")
		if hosts != nil {
			if err := unstructured.SetNestedStringSlice(current.Object, hosts, "spec", "hostnames"); err != nil {
				return err
			}
		}
		err := f.actors[0].Update(f.ctx, current)
		if apierrors.IsConflict(err) {
			return err
		}
		if err == nil {
			StopTrying("hostname policy was bypassed by an update through " + version).Now()
		}
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), reason) {
			return fmt.Errorf("expected hostname denial %q: %w", reason, err)
		}
		return nil
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	Expect(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	actual, _, err := unstructured.NestedStringSlice(obj.Object, "spec", "hostnames")
	Expect(err).NotTo(HaveOccurred())
	Expect(actual).To(Equal(original))
}

var _ = Describe("Gateway API route hostname versions", Label("tenant", "rules", "ingress", "gateway-hostname-versions"), func() {
	It("enforces hostname ownership on CREATE and UPDATE across served versions and tenants", func() {
		f := newIngressProfileFixture(func(name string) []*rules.NamespaceRuleBodyTenant {
			return []*rules.NamespaceRuleBodyTenant{
				ingressProfileRule("private", &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeAllow, Ingress: rules.NamespaceRuleEnforceIngressBody{Types: []rules.IngressType{rules.IngressTypeHTTPRoute}, Hostnames: []apiruntime.ExpressionMatch{{Exact: []string{name + ".example.com"}}}}}}),
				ingressProfileRule("private", &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeDeny, Metadata: []rules.MetadataRule{{APIGroups: []string{"gateway.networking.k8s.io/v1", "gateway.networking.k8s.io/v1beta1"}, Kinds: []string{"HTTPRoute"}, Labels: map[string]rules.MetadataValueRule{"projectcapsule.dev/blocked": {}}}}}}),
			}
		}, "httproutes")
		a, other, b := f.namespace(0, "private"), f.namespace(0, "other"), f.namespace(1, "private")
		hostA, hostB := f.tenants[0].Name+".example.com", f.tenants[1].Name+".example.com"
		waitHostnameVersionProfile(f, a, hostA, rules.ActionTypeAllow)
		waitHostnameVersionProfile(f, b, hostB, rules.ActionTypeAllow)
		waitHostnameVersionProfile(f, other, "", rules.ActionTypeAllow)
		for _, version := range []string{"v1", "v1beta1"} {
			allowed := createHostnameVersionRoute(f, 0, hostnameVersionRoute(version, a.Name, hostA))
			createHostnameVersionRoute(f, 1, hostnameVersionRoute(version, b.Name, hostB))
			createHostnameVersionRoute(f, 0, hostnameVersionRoute(version, other.Name, hostB))
			denyHostnameVersionCreate(f, hostnameVersionRoute(version, a.Name, hostB), "ingress hostname")
			denyHostnameVersionCreate(f, hostnameVersionRoute(version, a.Name, hostA, "platform.example.com"), "spec.hostnames[1]")
			denyHostnameVersionCreate(f, hostnameVersionRoute(version, a.Name), "hostname is required")
			denyHostnameVersionCreate(f, hostnameVersionRoute(version, b.Name, hostB), "cannot create resource")
			blocked := hostnameVersionRoute(version, a.Name, hostA)
			blocked.SetLabels(map[string]string{"env": "e2e", "projectcapsule.dev/blocked": "true"})
			denyHostnameVersionCreate(f, blocked, "projectcapsule.dev/blocked")
			denyHostnameVersionUpdate(f, version, allowed, []string{hostB}, "ingress hostname")
			denyHostnameVersionUpdate(f, version, allowed, nil, "hostname is required")
			Eventually(func() error {
				current := hostnameVersionRoute(version, a.Name)
				current.SetName(allowed.GetName())
				if err := f.actors[0].Get(f.ctx, client.ObjectKeyFromObject(current), current); err != nil {
					return err
				}
				labels := current.GetLabels()
				labels["projectcapsule.dev/updated-through"] = version
				current.SetLabels(labels)
				return f.actors[0].Update(f.ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(allowed), allowed)).To(Succeed())
				g.Expect(allowed.GetLabels()).To(HaveKeyWithValue("projectcapsule.dev/updated-through", version))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
	})

	It("recomputes version-independent hostname enforcement after namespace and rule changes", func() {
		f := newIngressProfileFixture(func(name string) []*rules.NamespaceRuleBodyTenant {
			return []*rules.NamespaceRuleBodyTenant{ingressProfileRule("private", &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{Action: rules.ActionTypeAllow, Ingress: rules.NamespaceRuleEnforceIngressBody{Types: []rules.IngressType{rules.IngressTypeHTTPRoute}, Hostnames: []apiruntime.ExpressionMatch{{Exact: []string{name + ".example.com"}}}}}})}
		}, "httproutes")
		ns := f.namespace(0, "other")
		host := f.tenants[0].Name + ".example.com"
		waitHostnameVersionProfile(f, ns, "", rules.ActionTypeAllow)
		routes := map[string]*unstructured.Unstructured{}
		for _, version := range []string{"v1", "v1beta1"} {
			routes[version] = createHostnameVersionRoute(f, 0, hostnameVersionRoute(version, ns.Name, "platform.example.com"))
		}
		Eventually(func() error {
			fresh := &corev1.Namespace{}
			if err := k8sClient.Get(f.ctx, client.ObjectKeyFromObject(ns), fresh); err != nil {
				return err
			}
			fresh.Labels[classNamespaceProfile] = "private"
			return k8sClient.Update(f.ctx, fresh)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		waitHostnameVersionProfile(f, ns, host, rules.ActionTypeAllow)
		for _, version := range []string{"v1", "v1beta1"} {
			denyHostnameVersionUpdate(f, version, routes[version], []string{"platform.example.com"}, "ingress hostname")
		}
		Eventually(func() error {
			fresh := &capsule.Tenant{}
			if err := k8sClient.Get(f.ctx, client.ObjectKeyFromObject(f.tenants[0]), fresh); err != nil {
				return err
			}
			for _, rule := range fresh.Spec.Rules {
				if rule.NamespaceRuleBodyNamespace != nil && rule.Enforce != nil && len(rule.Enforce.Ingress.Hostnames) > 0 {
					rule.Enforce.Action = rules.ActionTypeDeny
				}
			}
			return k8sClient.Update(f.ctx, fresh)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		waitHostnameVersionProfile(f, ns, host, rules.ActionTypeDeny)
		for _, version := range []string{"v1", "v1beta1"} {
			denyHostnameVersionCreate(f, hostnameVersionRoute(version, ns.Name, host), "denied")
			createHostnameVersionRoute(f, 0, hostnameVersionRoute(version, ns.Name, "platform.example.com"))
		}
		Eventually(func() error {
			fresh := &corev1.Namespace{}
			if err := k8sClient.Get(f.ctx, client.ObjectKeyFromObject(ns), fresh); err != nil {
				return err
			}
			fresh.Labels[classNamespaceProfile] = "other"
			return k8sClient.Update(f.ctx, fresh)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		waitHostnameVersionProfile(f, ns, "", rules.ActionTypeAllow)
		for _, version := range []string{"v1", "v1beta1"} {
			createHostnameVersionRoute(f, 0, hostnameVersionRoute(version, ns.Name, host))
		}
	})
})
