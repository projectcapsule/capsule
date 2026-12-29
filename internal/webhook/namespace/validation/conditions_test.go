// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
	"github.com/projectcapsule/capsule/pkg/users"
)

const capsuleControllerUsername = "system:serviceaccount:capsule-system:capsule"

// capsuleConditionFixture returns a tenant namespace that already reports
// Capsule's condition, and a client counting the reads admission makes.
func capsuleConditionFixture(t testing.TB, terminating bool, tenantRules ...*rules.NamespaceRuleBodyTenant) (client.WithWatch, *corev1.Namespace, *int) {
	t.Helper()
	t.Setenv(configuration.EnvironmentServiceaccountName, "capsule")
	t.Setenv(configuration.EnvironmentControllerNamespace, "capsule-system")

	reads := 0
	cl := fake.NewClientBuilder().WithScheme(namespaceValidationScheme(t)).
		WithObjects(&capsulev1beta2.Tenant{Name: "solar", UID: "solar-uid", Spec: capsulev1beta2.TenantSpec{Rules: tenantRules}}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				reads++

				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	ns := namespaceWithTenantReference("workloads", "solar", "solar-uid")
	ns.UID = "workloads-uid"
	active := meta.NewNamespaceCordonedCondition(false)
	active.LastTransitionTime = metav1.NewTime(time.Unix(0, 0).UTC())
	ns.Status.Conditions = []corev1.NamespaceCondition{active}

	if terminating {
		now := metav1.Now()
		ns.DeletionTimestamp = &now
		ns.Status.Phase = corev1.NamespaceTerminating
		ns.Spec.Finalizers = []corev1.FinalizerName{corev1.FinalizerKubernetes}
	}

	return cl, ns, &reads
}

func capsuleConditionUpdate(t testing.TB, cl client.WithWatch, oldNs, newNs *corev1.Namespace, subresource string, user authenticationv1.UserInfo, chain ...handlers.TypedHandlerWithTenantUser[*corev1.Namespace]) *admission.Response {
	t.Helper()

	req := namespaceUpdateRequest(t, oldNs, newNs, subresource)
	req.UserInfo = user
	req.Kind = metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"}

	recorder := events.NewEventRecorder(nil, logr.Discard(), nil, nil)

	return NamespaceHandler(lifecycleConfiguration{}, chain...).OnUpdate(cl, cl, admission.NewDecoder(cl.Scheme()), recorder)(t.Context(), req)
}

// Namespace status RBAC is not enough to add, change or remove a Capsule
// condition, for any identity but the controller, on active and terminating
// namespaces alike. The denial costs no read.
func TestNamespaceHandlerProtectsCapsuleConditions(t *testing.T) {
	later := metav1.NewTime(time.Unix(3600, 0).UTC())

	changes := map[string]func(old, ns *corev1.Namespace){
		"add":             func(old, _ *corev1.Namespace) { old.Status.Conditions = nil },
		"flip status":     func(_, ns *corev1.Namespace) { ns.Status.Conditions[0] = meta.NewNamespaceCordonedCondition(true) },
		"rewrite reason":  func(_, ns *corev1.Namespace) { ns.Status.Conditions[0].Reason = "Forged" },
		"rewrite message": func(_, ns *corev1.Namespace) { ns.Status.Conditions[0].Message = "forged" },
		"move transition": func(_, ns *corev1.Namespace) { ns.Status.Conditions[0].LastTransitionTime = later },
		"remove":          func(_, ns *corev1.Namespace) { ns.Status.Conditions = nil },
		"add readiness": func(_, ns *corev1.Namespace) {
			ns.Status.Conditions = append(ns.Status.Conditions, corev1.NamespaceCondition{Type: meta.NamespaceConditionPrefix + "Readiness-configuration", Status: corev1.ConditionTrue})
		},
	}

	identities := map[string]authenticationv1.UserInfo{
		"cluster admin":          {Username: "kubernetes-admin", Groups: []string{"system:masters", "system:authenticated"}},
		"capsule administrator":  {Username: "admin"},
		"tenant owner":           {Username: "alice"},
		"namespace controller":   {Username: "system:serviceaccount:kube-system:namespace-controller", Groups: []string{"system:serviceaccounts", "system:serviceaccounts:kube-system"}},
		"controller manager":     {Username: "system:kube-controller-manager"},
		"other capsule identity": {Username: "system:serviceaccount:capsule-system:capsule-proxy"},
	}

	for _, terminating := range []bool{false, true} {
		for _, subresource := range []string{"status", ""} {
			for change, apply := range changes {
				for identity, user := range identities {
					name := "active"
					if terminating {
						name = "terminating"
					}

					t.Run(name+"/"+subresource+"/"+change+"/"+identity, func(t *testing.T) {
						cl, oldNs, reads := capsuleConditionFixture(t, terminating)
						newNs := oldNs.DeepCopy()
						apply(oldNs, newNs)

						response := capsuleConditionUpdate(t, cl, oldNs, newNs, subresource, user)
						if response == nil || response.Allowed || response.Result.Message != capsuleNamespaceConditionsDenied {
							t.Fatalf("response = %v, want %q", response, capsuleNamespaceConditionsDenied)
						}

						if *reads != 0 {
							t.Fatalf("denial made %d reads, want none", *reads)
						}
					})
				}
			}
		}
	}
}

// The controller's report costs admission no read, on active and terminating
// namespaces alike.
func TestNamespaceHandlerLetsTheControllerPublishConditions(t *testing.T) {
	for _, terminating := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "terminating"}[terminating], func(t *testing.T) {
			cl, oldNs, reads := capsuleConditionFixture(t, terminating)
			newNs := oldNs.DeepCopy()
			newNs.Status.Conditions[0] = meta.NewNamespaceCordonedCondition(true)
			newNs.Status.Conditions[0].LastTransitionTime = metav1.Now()

			if response := capsuleConditionUpdate(t, cl, oldNs, newNs, "status", authenticationv1.UserInfo{Username: capsuleControllerUsername}); response != nil || *reads != 0 {
				t.Fatalf("controller status write response = %v after %d reads, want it to continue without reads", response, *reads)
			}
		})
	}
}

// A namespace that already breaks a metadata rule rejects every update. The
// controller's report changes no metadata, so the rule must not block it, or
// one such namespace would keep its Tenant failing after an upgrade.
func TestNamespaceHandlerLetsTheControllerReportOnANamespaceThatBreaksARule(t *testing.T) {
	requireEnv := &rules.NamespaceRuleBodyTenant{NamespaceRuleBodyNamespace: &rules.NamespaceRuleBodyNamespace{Enforce: &rules.NamespaceRuleEnforceBody{
		Action: rules.ActionTypeAllow,
		Metadata: []rules.MetadataRule{{
			APIGroups: []string{"v1"},
			Kinds:     []string{"Namespace"},
			Labels:    map[string]rules.MetadataValueRule{"env": {Required: true}},
		}},
	}}}
	chain := RulesMetadataHandler(cache.NewRegexCache(), lifecycleConfiguration{})
	controller := authenticationv1.UserInfo{Username: capsuleControllerUsername}

	report := func(ns *corev1.Namespace) {
		ns.Status.Conditions[0] = meta.NewNamespaceCordonedCondition(true)
		ns.Status.Conditions[0].LastTransitionTime = metav1.Now()
	}

	expectRequiredLabelDenial := func(t *testing.T, response *admission.Response) {
		t.Helper()

		if response == nil || response.Allowed || !strings.Contains(response.Result.Message, `"env" is required`) {
			t.Fatalf("response = %v, want the required label denial", response)
		}
	}

	t.Run("other status writers are denied by the rule", func(t *testing.T) {
		cl, oldNs, _ := capsuleConditionFixture(t, false, requireEnv)
		newNs := oldNs.DeepCopy()
		newNs.Status.Conditions = append(newNs.Status.Conditions, corev1.NamespaceCondition{Type: "example.com/Probe", Status: corev1.ConditionTrue, Reason: "Probed", LastTransitionTime: metav1.Now()})

		expectRequiredLabelDenial(t, capsuleConditionUpdate(t, cl, oldNs, newNs, "status", authenticationv1.UserInfo{Username: "probe"}, chain))
	})

	t.Run("the controller's report passes without reads", func(t *testing.T) {
		cl, oldNs, reads := capsuleConditionFixture(t, false, requireEnv)
		newNs := oldNs.DeepCopy()
		report(newNs)

		if response := capsuleConditionUpdate(t, cl, oldNs, newNs, "status", controller, chain); response != nil || *reads != 0 {
			t.Fatalf("controller report response = %v after %d reads, want it to continue without reads", response, *reads)
		}
	})

	t.Run("a controller write that changes metadata is still checked", func(t *testing.T) {
		cl, oldNs, _ := capsuleConditionFixture(t, false, requireEnv)
		newNs := oldNs.DeepCopy()
		report(newNs)
		newNs.Labels["team"] = "platform"

		expectRequiredLabelDenial(t, capsuleConditionUpdate(t, cl, oldNs, newNs, "status", controller, chain))
	})
}

// Native and foreign conditions stay with their owners: the namespace
// controller still finalizes without Tenant reads, and others may report
// their own conditions next to Capsule's.
func TestNamespaceHandlerLeavesOtherConditionsAlone(t *testing.T) {
	t.Run("namespace controller during termination", func(t *testing.T) {
		cl, oldNs, reads := capsuleConditionFixture(t, true)
		newNs := oldNs.DeepCopy()
		newNs.Status.Conditions = append(newNs.Status.Conditions,
			corev1.NamespaceCondition{Type: corev1.NamespaceDeletionContentFailure, Status: corev1.ConditionFalse, Reason: "ContentDeleted", LastTransitionTime: metav1.Now()},
			corev1.NamespaceCondition{Type: corev1.NamespaceContentRemaining, Status: corev1.ConditionTrue, Reason: "SomeResourcesRemain", LastTransitionTime: metav1.Now()},
		)

		user := authenticationv1.UserInfo{Username: "system:serviceaccount:kube-system:namespace-controller", Groups: []string{"system:serviceaccounts", "system:serviceaccounts:kube-system"}}
		if response := capsuleConditionUpdate(t, cl, oldNs, newNs, "status", user); response != nil || *reads != 0 {
			t.Fatalf("response = %v after %d reads, want the lifecycle shortcut", response, *reads)
		}

		finalized := newNs.DeepCopy()
		finalized.Spec.Finalizers = nil

		if response := capsuleConditionUpdate(t, cl, newNs, finalized, "finalize", user); response != nil || *reads != 0 {
			t.Fatalf("finalize response = %v after %d reads, want the lifecycle shortcut", response, *reads)
		}
	})

	t.Run("foreign condition on an active namespace", func(t *testing.T) {
		cl, oldNs, _ := capsuleConditionFixture(t, false)
		newNs := oldNs.DeepCopy()
		newNs.Status.Conditions = append([]corev1.NamespaceCondition{{Type: "example.com/Probe", Status: corev1.ConditionTrue, Reason: "Probed", LastTransitionTime: metav1.Now()}}, newNs.Status.Conditions...)

		if response := capsuleConditionUpdate(t, cl, oldNs, newNs, "status", authenticationv1.UserInfo{Username: "admin"}); response != nil {
			t.Fatalf("response = %v, want the foreign condition to pass", response)
		}
	})
}

// Cordoning admission decides from Tenant.spec.cordoned, so a missing or
// stale condition can neither cordon nor uncordon a namespace.
func TestNamespaceCordoningIgnoresTheReportedCondition(t *testing.T) {
	recorder := events.NewEventRecorder(nil, logr.Discard(), nil, nil)
	cordoned := meta.NewNamespaceCordonedCondition(true)
	active := meta.NewNamespaceCordonedCondition(false)
	owner := users.NewAdmissionUser(users.AdmissionUserCapsule, authenticationv1.UserInfo{Username: "alice"})
	admin := users.NewAdmissionUser(users.AdmissionUserAdmin, authenticationv1.UserInfo{Username: "admin"})

	for name, tc := range map[string]struct {
		tenantCordoned bool
		condition      *corev1.NamespaceCondition
		user           users.AdmissionUser
		denied         bool
	}{
		"cordoned tenant without condition":   {tenantCordoned: true, user: owner, denied: true},
		"cordoned tenant, condition behind":   {tenantCordoned: true, condition: &active, user: owner, denied: true},
		"active tenant, condition behind":     {condition: &cordoned, user: owner},
		"cordoned tenant, administrator":      {tenantCordoned: true, condition: &active, user: admin},
		"active tenant, condition up to date": {condition: &active, user: owner},
	} {
		for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update, admissionv1.Delete} {
			t.Run(name+"/"+string(operation), func(t *testing.T) {
				tnt := &capsulev1beta2.Tenant{Name: "solar", UID: "solar-uid", Spec: capsulev1beta2.TenantSpec{Cordoned: tc.tenantCordoned}}
				ns := namespaceWithTenantReference("workloads", tnt.Name, string(tnt.UID))

				if tc.condition != nil {
					ns.Status.Conditions = []corev1.NamespaceCondition{*tc.condition}
				}

				req := admission.Request{Operation: operation, UserInfo: authenticationv1.UserInfo{Username: tc.user.Username, Groups: tc.user.Groups}}
				h := CordoningHandler(nil)

				var response *admission.Response

				switch operation {
				case admissionv1.Create:
					response = h.OnCreate(nil, nil, tc.user, ns, nil, recorder, tnt)(t.Context(), req)
				case admissionv1.Update:
					response = h.OnUpdate(nil, nil, tc.user, ns, ns.DeepCopy(), nil, recorder, tnt)(t.Context(), req)
				default:
					response = h.OnDelete(nil, nil, tc.user, ns, nil, recorder, tnt)(t.Context(), req)
				}

				if denied := response != nil && !response.Allowed; denied != tc.denied {
					t.Fatalf("response = %v, want denied=%t", response, tc.denied)
				}
			})
		}
	}
}
