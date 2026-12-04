// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/internal/cache"
	"github.com/projectcapsule/capsule/pkg/api/rules"
	"github.com/projectcapsule/capsule/pkg/ruleengine"
	ad "github.com/projectcapsule/capsule/pkg/runtime/admission"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
	webhookutils "github.com/projectcapsule/capsule/pkg/runtime/webhook/utils"
)

// StorageClassHandler validates claims and embedded claim templates under the
// originating request identity. It also checks native nil-to-name defaulting,
// while unchanged claim/Pod references, status, resize and deletion skip before
// tenant/ruleset reads.
func StorageClassHandler(cfg configuration.Configuration, regex *cache.RegexCache, selectors *cache.LabelSelectorCache, compiler ruleengine.ConditionCompiler) handlers.Handler {
	if regex == nil {
		regex = cache.NewRegexCache()
	}

	if selectors == nil {
		selectors = cache.NewLabelSelectorCache()
	}

	return handlers.MatchingRequest(func(req admission.Request) bool {
		if req.SubResource == "scale" {
			up, err := claimScaleUp(req)

			return up || err != nil
		}

		refs, err := requestedStorageClasses(req)

		return err != nil || len(refs) > 0
	},
		&handlers.TypedTenantWithRulesetHandler[*metav1.PartialObjectMetadata]{Factory: func() *metav1.PartialObjectMetadata { return &metav1.PartialObjectMetadata{} }, Configuration: cfg, Handlers: []handlers.TypedHandlerWithTenantWithRuleset[*metav1.PartialObjectMetadata]{&storageClassRules{regex: regex, selectors: selectors, compiler: compiler}}})
}

type storageClassRules struct {
	regex     *cache.RegexCache
	selectors *cache.LabelSelectorCache
	compiler  ruleengine.ConditionCompiler
}

func storageReference(values []classValue, name *string, annotations map[string]string, path, template string) []classValue {
	annotation, hasAnnotation := annotations[corev1.BetaStorageClassAnnotation]
	if name == nil && !hasAnnotation {
		values = append(values, classValue{Path: path, template: template})
	}

	if name != nil && *name != "" {
		values = append(values, classValue{Value: ruleengine.Value{Value: *name, Path: path}, template: template})
	}

	if annotation != "" && (name == nil || annotation != *name) {
		values = append(values, classValue{Value: ruleengine.Value{Value: annotation, Path: path + " (legacy annotation)"}, template: template + "/annotation"})
	}

	return values
}

func storageClassValues(gvk schema.GroupVersionKind, raw []byte) ([]classValue, error) {
	var values []classValue

	if isClaim(gvk) {
		var claim struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec claimClass `json:"spec"`
		}

		if err := json.Unmarshal(raw, &claim); err != nil {
			return nil, err
		}

		return storageReference(values, claim.Spec.StorageClassName, claim.Metadata.Annotations, "spec.storageClassName", ""), nil
	}

	var obj templateFields
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}

	target, _ := rules.WorkloadTargetForGVK(gvk)

	var volumes []ephemeralVolume

	path := "spec.volumes"

	switch {
	case target == rules.ValidatePod:
		volumes = obj.Spec.Volumes
	case target == rules.ValidateCronJob:
		if job := obj.Spec.JobTemplate; job != nil && job.Spec.Template != nil {
			volumes = job.Spec.Template.Spec.Volumes
			path = "spec.jobTemplate.spec.template.spec.volumes"
		}
	case obj.Spec.Template != nil:
		volumes = obj.Spec.Template.Spec.Volumes
		path = "spec.template.spec.volumes"
	}

	for i, v := range volumes {
		if v.Ephemeral != nil && v.Ephemeral.VolumeClaimTemplate != nil {
			t := v.Ephemeral.VolumeClaimTemplate
			values = storageReference(values, t.Spec.StorageClassName, t.Metadata.Annotations, fmt.Sprintf("%s[%d](%s).ephemeral.volumeClaimTemplate.spec.storageClassName", path, i, v.Name), "volume/"+v.Name)
		}
	}

	if target == rules.ValidateStatefulSet {
		for i, t := range obj.Spec.VolumeClaimTemplates {
			values = storageReference(values, t.Spec.StorageClassName, t.Metadata.Annotations, fmt.Sprintf("spec.volumeClaimTemplates[%d](%s).spec.storageClassName", i, t.Metadata.Name), "claim/"+t.Metadata.Name)
		}
	}

	return values, nil
}

func requestedStorageClasses(req admission.Request) ([]classValue, error) {
	gvk := schema.GroupVersionKind{Group: req.Kind.Group, Version: req.Kind.Version, Kind: req.Kind.Kind}
	if req.SubResource != "" || (req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) || !setsAttributeClasses(gvk) {
		return nil, nil
	}

	if !isClaim(gvk) && !bytes.Contains(req.Object.Raw, []byte("volumeClaimTemplate")) {
		return nil, nil
	}

	values, err := storageClassValues(gvk, req.Object.Raw)
	if err != nil || req.Operation != admissionv1.Update || len(values) == 0 {
		return values, err
	}

	recheck, err := recheckClaimTemplates(gvk, req)
	if err != nil || recheck {
		return values, err
	}

	previous, err := storageClassValues(gvk, req.OldObject.Raw)
	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(values, func(value classValue) bool {
		return slices.ContainsFunc(previous, func(old classValue) bool {
			return old.template == value.template && old.Value.Value == value.Value.Value
		})
	}), nil
}

func (h *storageClassRules) OnCreate(_ client.Client, r client.Reader, obj *metav1.PartialObjectMetadata, _ admission.Decoder, rec events.EventRecorder, tnt *capsule.Tenant, bodies []*rules.NamespaceRuleBodyNamespace) handlers.Func {
	return h.validate(r, obj, rec, tnt, bodies)
}

func (h *storageClassRules) OnUpdate(_ client.Client, r client.Reader, _ *metav1.PartialObjectMetadata, obj *metav1.PartialObjectMetadata, _ admission.Decoder, rec events.EventRecorder, tnt *capsule.Tenant, bodies []*rules.NamespaceRuleBodyNamespace) handlers.Func {
	return h.validate(r, obj, rec, tnt, bodies)
}

func (*storageClassRules) OnDelete(client.Client, client.Reader, *metav1.PartialObjectMetadata, admission.Decoder, events.EventRecorder, *capsule.Tenant, []*rules.NamespaceRuleBodyNamespace) handlers.Func {
	return func(context.Context, admission.Request) *admission.Response { return nil }
}

func (h *storageClassRules) validate(reader client.Reader, obj *metav1.PartialObjectMetadata, rec events.EventRecorder, tnt *capsule.Tenant, bodies []*rules.NamespaceRuleBodyNamespace) handlers.Func {
	return func(ctx context.Context, req admission.Request) *admission.Response {
		requestRecorder := rec
		if req.DryRun != nil && *req.DryRun {
			requestRecorder = events.NewDiscardRecorder()
		}

		all := ruleengine.EnforceBodiesFromNamespaceRules(bodies)
		if !slices.ContainsFunc(all, func(body *rules.NamespaceRuleEnforceBody) bool {
			return body != nil && len(body.Storage.Classes.Storage) > 0
		}) {
			return nil
		}

		classRequest, conditionObject, err := claimTemplateRequest(ctx, reader, req)
		if err != nil {
			return handlers.ErroredResponse(err)
		}

		var eventObject client.Object = obj
		if conditionObject != nil {
			eventObject = conditionObject
		}

		enforce, err := ruleengine.FilterEnforcementConditions(ctx, ruleengine.NewConditionEvaluator(h.compiler, req.AdmissionRequest), conditionObject, all, func(body *rules.NamespaceRuleEnforceBody) bool { return len(body.Storage.Classes.Storage) > 0 })
		if err != nil {
			return ad.Deny(fmt.Sprintf("enforce: %s", err))
		}

		if len(enforce) == 0 {
			return nil
		}

		refs, err := requestedStorageClasses(classRequest)
		if err != nil {
			return handlers.ErroredResponse(err)
		}

		requestReader := reader
		if len(refs) > 1 {
			requestReader = webhookutils.NewRequestCachingReader(reader)
		}

		for _, ref := range refs {
			var result *ruleengine.Evaluation
			if ref.Value.Value == "" {
				result = missingStorageClass(ref.Value, enforce)
			} else {
				result, err = h.evaluate(ctx, requestReader, ref.Value, enforce)
			}

			if err != nil {
				return handlers.ErroredResponse(err)
			}

			for _, audit := range result.Audits {
				requestRecorder.LabeledEvent(eventObject, corev1.EventTypeNormal, events.ReasonNamespaceRuleAudit, events.ActionRuleAudit, audit.Message).WithRelated(tnt).WithTenantLabel(tnt).WithRequestAnnotations(req).Emit(ctx)
			}

			if blocked := result.BlockingError(); blocked != nil {
				requestRecorder.LabeledEvent(eventObject, corev1.EventTypeWarning, result.Blocking.EventReason, events.ActionValidationDenied, blocked.Error()).WithRelated(tnt).WithTenantLabel(tnt).WithRequestAnnotations(req).Emit(ctx)

				return ad.Deny(blocked.Error())
			}
		}

		return nil
	}
}

func missingStorageClass(ref ruleengine.Value, bodies []*rules.NamespaceRuleEnforceBody) *ruleengine.Evaluation {
	result := &ruleengine.Evaluation{}

	for _, body := range bodies {
		if len(body.Storage.Classes.Storage) == 0 {
			continue
		}

		d := &ruleengine.Decision{SetName: "storage class", EventReason: events.ReasonMissingStorageClass, Action: body.Action.OrDefault(), Value: ref, Message: "storage class is required at " + ref.Path + " by namespace class rules; use an explicit empty string to opt out of provisioning"}
		if d.Action == rules.ActionTypeAudit {
			result.Audits = append(result.Audits, d)
		} else {
			result.Blocking = d
		}
	}

	return result
}

func (h *storageClassRules) evaluate(ctx context.Context, reader client.Reader, ref ruleengine.Value, bodies []*rules.NamespaceRuleEnforceBody) (*ruleengine.Evaluation, error) {
	var class *storagev1.StorageClass

	read := false
	enforcing := false

	return ruleengine.EvaluateEnforce(ref, bodies, ruleengine.Set[rules.ClassMatch, ruleengine.Value]{Name: "storage class", EventReason: events.ReasonForbiddenStorageClass, Values: func(v ruleengine.Value) []ruleengine.Value { return []ruleengine.Value{v} }, Rules: func(body *rules.NamespaceRuleEnforceBody) []rules.ClassMatch {
		enforcing = body.Action.OrDefault() != rules.ActionTypeAudit

		return rules.ClassesToMatch(body.Action, body.Storage.Classes.Storage, h.regex, ref.Value)
	}, Matches: func(match rules.ClassMatch, value ruleengine.Value) (ruleengine.Match, error) {
		if match.HasNameMatch() {
			matched, err := match.NameMatch().MatchesWithExpressionMatcher(h.regex, value.Value)
			if err != nil || matched {
				return ruleengine.Match{Matched: matched}, err
			}
		}

		if !match.HasSelector() {
			return ruleengine.Match{}, nil
		}

		if !read {
			read = true

			class = &storagev1.StorageClass{}
			if err := reader.Get(ctx, client.ObjectKey{Name: value.Value}, class); err != nil {
				class = nil

				if !apierrors.IsNotFound(err) {
					return ruleengine.Match{}, fmt.Errorf("get StorageClass %q: %w", value.Value, err)
				}
			}
		}

		if class == nil {
			if enforcing {
				return ruleengine.Match{}, fmt.Errorf("StorageClass %q cannot be resolved for class selector enforcement", value.Value)
			}

			return ruleengine.Match{}, nil
		}

		selector, err := h.selectors.GetOrCompile(match.Selector)
		if err != nil {
			return ruleengine.Match{}, err
		}

		return ruleengine.Match{Matched: selector.Matches(labels.Set(class.Labels))}, nil
	}, RuleDescription: rules.ClassMatch.Describe, AllowedDescription: "Allowed storage classes"})
}
