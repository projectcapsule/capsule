// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package defaults

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	tenantindex "github.com/projectcapsule/capsule/pkg/runtime/indexers/tenant"
)

var pvcResource = metav1.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}

type storageCountingClient struct {
	client.Client

	gets  atomic.Int64
	lists atomic.Int64
}

func (c *storageCountingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets.Add(1)

	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *storageCountingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.lists.Add(1)

	return c.Client.List(ctx, list, opts...)
}

func storageScheme(tb testing.TB) *runtime.Scheme {
	tb.Helper()

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, storagev1.AddToScheme, capsulev1beta2.AddToScheme} {
		if err := add(scheme); err != nil {
			tb.Fatal(err)
		}
	}

	return scheme
}

func newStorageClient(tb testing.TB, scheme *runtime.Scheme, funcs *interceptor.Funcs, objects ...client.Object) *storageCountingClient {
	tb.Helper()

	index := tenantindex.NamespacesReference{}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithIndex(&capsulev1beta2.Tenant{}, index.Field(), index.Func())
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}

	return &storageCountingClient{Client: builder.Build()}
}

func storageTenant(name string, classes *api.DefaultAllowedListSpec, namespaces ...string) *capsulev1beta2.Tenant {
	return &capsulev1beta2.Tenant{
		Name:   name,
		UID:    types.UID(name),
		Spec:   capsulev1beta2.TenantSpec{StorageClasses: classes},
		Status: capsulev1beta2.TenantStatus{Namespaces: namespaces},
	}
}

func storageClass(name string, annotations map[string]string) *storagev1.StorageClass {
	return &storagev1.StorageClass{Name: name, Annotations: annotations, Provisioner: "kubernetes.io/no-provisioner"}
}

// storageFixtures returns tenants with distinct defaults and the classes they
// reference, so a result that leaks between tenants changes the outcome.
func storageFixtures() []client.Object {
	objects := []client.Object{
		solarTenant(),
		storageTenant("wind", &api.DefaultAllowedListSpec{Default: "wind-gold"}, "wind-prod"),
		storageTenant("oil", &api.DefaultAllowedListSpec{Exact: []string{"oil-only"}}, "oil-prod"),
		storageTenant("gas", nil, "gas-prod"),
	}
	for _, obj := range objects {
		objects = append(objects, storageNamespaceFixtures(obj.(*capsulev1beta2.Tenant))...)
	}
	return append(objects, storageClasses()...)
}

func storageNamespaceFixtures(tnt *capsulev1beta2.Tenant) []client.Object {
	objects := make([]client.Object, 0, len(tnt.Status.Namespaces))
	for _, name := range tnt.Status.Namespaces {
		objects = append(objects, &corev1.Namespace{Name: name, Labels: map[string]string{meta.TenantLabel: tnt.Name}, OwnerReferences: []metav1.OwnerReference{{APIVersion: capsulev1beta2.GroupVersion.String(), Kind: "Tenant", Name: tnt.Name, UID: tnt.UID}}})
	}
	return objects
}

func solarTenant() *capsulev1beta2.Tenant {
	return storageTenant("solar", &api.DefaultAllowedListSpec{Default: "solar-gold", Exact: []string{"solar-silver"}}, "solar-prod", "solar-dev")
}

func storageClasses() []client.Object {
	return []client.Object{
		storageClass("solar-gold", nil),
		storageClass("solar-silver", map[string]string{"storageclass.kubernetes.io/is-default-class": "false"}),
		storageClass("standard", map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}),
	}
}

func pvcRequest(tb testing.TB, operation admissionv1.Operation, namespace string, class *string) admission.Request {
	tb.Helper()

	pvc := &corev1.PersistentVolumeClaim{
		APIVersion: "v1", Kind: "PersistentVolumeClaim",
		Name: "data", Namespace: namespace, Labels: map[string]string{"app": "database"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: class,
		},
	}

	raw, err := json.Marshal(pvc)
	if err != nil {
		tb.Fatal(err)
	}

	request := admission.Request{
		Operation: operation, Namespace: namespace, Resource: pvcResource,
		Object: runtime.RawExtension{Raw: raw},
	}
	if operation == admissionv1.Update {
		request.OldObject = runtime.RawExtension{Raw: raw}
	}

	return request
}

func runPVCDefaults(c client.Client, decoder admission.Decoder, request admission.Request) *admission.Response {
	h := Handler(nil, nil, nil)
	if request.Operation == admissionv1.Update {
		return h.OnUpdate(c, nil, decoder, nil)(context.Background(), request)
	}

	return h.OnCreate(c, nil, decoder, nil)(context.Background(), request)
}

// admittedClass applies the patches of the response to the request object and
// returns the storage class the API server would persist.
func admittedClass(t *testing.T, request admission.Request, response *admission.Response) *string {
	t.Helper()

	patched := request.Object.Raw
	if len(response.Patches) > 0 {
		for _, operation := range response.Patches {
			if operation.Path != "/spec/storageClassName" {
				t.Fatalf("unexpected patch of an unrelated field: %#v", operation)
			}
		}

		encoded, err := json.Marshal(response.Patches)
		if err != nil {
			t.Fatal(err)
		}

		patch, err := jsonpatch.DecodePatch(encoded)
		if err != nil {
			t.Fatal(err)
		}

		if patched, err = patch.Apply(patched); err != nil {
			t.Fatal(err)
		}
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := json.Unmarshal(patched, pvc); err != nil {
		t.Fatal(err)
	}

	if pvc.Labels["app"] != "database" || len(pvc.Spec.AccessModes) != 1 {
		t.Fatalf("unrelated fields were not preserved: %#v", pvc)
	}

	return pvc.Spec.StorageClassName
}

func TestPVCStorageClassDefaults(t *testing.T) {
	cases := []struct {
		name      string
		namespace string
		class     *string
		want      *string
		// gets counts class reads; CREATE also resolves the effective namespace profile.
		gets, lists int64
	}{
		{name: "omitted class gets the tenant default", namespace: "solar-prod", want: new("solar-gold"), lists: 1},
		{name: "tenant default class is kept without a lookup", namespace: "solar-prod", class: new("solar-gold"), want: new("solar-gold"), lists: 1},
		{name: "existing class that is not the cluster default is kept", namespace: "solar-prod", class: new("solar-silver"), want: new("solar-silver"), gets: 1, lists: 1},
		{name: "cluster default class is replaced with the tenant default", namespace: "solar-dev", class: new("standard"), want: new("solar-gold"), gets: 1, lists: 1},
		{name: "class that does not exist is left to validation", namespace: "solar-prod", class: new("default"), want: new("default"), gets: 1, lists: 1},
		{name: "empty class that does not exist is left to validation", namespace: "solar-prod", class: new(""), want: new(""), gets: 1, lists: 1},
		{name: "omitted class gets the default of the namespace tenant", namespace: "wind-prod", want: new("wind-gold"), lists: 1},
		{name: "class that does not exist is left to validation in another tenant", namespace: "wind-prod", class: new("default"), want: new("default"), gets: 1, lists: 1},
		{name: "default of another tenant is not treated as the tenant default", namespace: "wind-prod", class: new("solar-gold"), want: new("solar-gold"), gets: 1, lists: 1},
		{name: "tenant without a default skips the class lookup", namespace: "oil-prod", class: new("default"), want: new("default"), lists: 1},
		{name: "tenant without storage classes skips the class lookup", namespace: "gas-prod", class: new("default"), want: new("default"), lists: 1},
		{name: "namespace outside tenants is not mutated", namespace: "kube-system", class: new("default"), want: new("default"), lists: 1},
	}

	scheme := storageScheme(t)
	decoder := admission.NewDecoder(scheme)

	for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
		for _, tc := range cases {
			t.Run(string(operation)+"/"+tc.name, func(t *testing.T) {
				c := newStorageClient(t, scheme, nil, storageFixtures()...)
				request := pvcRequest(t, operation, tc.namespace, tc.class)

				response := runPVCDefaults(c, decoder, request)
				if response == nil || !response.Allowed {
					t.Fatalf("expected the request to be allowed, got %#v", response)
				}

				got := admittedClass(t, request, response)
				switch {
				case tc.want == nil && got != nil:
					t.Fatalf("expected no storage class, got %q", *got)
				case tc.want != nil && (got == nil || *got != *tc.want):
					t.Fatalf("expected storage class %q, got %v", *tc.want, got)
				}

				wantGets := tc.gets
				if operation == admissionv1.Create && (tc.namespace == "solar-prod" || tc.namespace == "solar-dev" || tc.namespace == "wind-prod") {
					wantGets += 3
				}
				if gets, lists := c.gets.Load(), c.lists.Load(); gets != wantGets || lists != tc.lists {
					t.Fatalf("expected %d gets and %d indexed Tenant lists, got %d and %d", wantGets, tc.lists, gets, lists)
				}
			})
		}
	}
}

func TestPVCStorageClassDefaultsLookupErrors(t *testing.T) {
	scheme := storageScheme(t)
	decoder := admission.NewDecoder(scheme)
	failure := errors.New("cache is unavailable")

	t.Run("StorageClass lookup error denies the request", func(t *testing.T) {
		c := newStorageClient(t, scheme, &interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*storagev1.StorageClass); ok {
					return failure
				}

				return c.Get(ctx, key, obj, opts...)
			},
		}, storageFixtures()...)

		response := runPVCDefaults(c, decoder, pvcRequest(t, admissionv1.Create, "solar-prod", new("solar-silver")))
		if response == nil || response.Allowed {
			t.Fatalf("expected a denial, got %#v", response)
		}

		if message := response.Result.Message; !strings.Contains(message, "Failed to resolve Storage Class solar-silver") || !strings.Contains(message, failure.Error()) {
			t.Fatalf("unexpected denial message %q", message)
		}
	})

	t.Run("Tenant lookup error fails the request", func(t *testing.T) {
		c := newStorageClient(t, scheme, &interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return failure
			},
		}, storageFixtures()...)

		response := runPVCDefaults(c, decoder, pvcRequest(t, admissionv1.Create, "solar-prod", new("default")))
		if response == nil || response.Allowed || response.Result.Code != http.StatusInternalServerError {
			t.Fatalf("expected an internal error, got %#v", response)
		}

		if c.gets.Load() != 0 {
			t.Fatalf("expected no StorageClass lookup after a failed Tenant lookup, got %d", c.gets.Load())
		}
	})
}

// Kubernetes uses the deprecated beta annotation before spec.storageClassName,
// and its DefaultStorageClass admission plugin leaves annotated claims
// unchanged. The Tenant default must do the same, so that the validating
// webhook checks the class the claim requests (GHSA-j46m-jg7v-mcch).
func TestMutatePVCDefaultsBetaStorageClassAnnotation(t *testing.T) {
	t.Parallel()

	scheme := storageScheme(t)

	cases := []struct {
		name        string
		spec        *string
		annotation  *string
		wantDefault bool
		wantLists   int
	}{
		{name: "annotation only", annotation: new("premium")},
		{name: "annotation of an allowed class", annotation: new("silver")},
		{name: "annotation and spec", spec: new("gold"), annotation: new("premium")},
		{name: "empty annotation", annotation: new("")},
		{name: "no class", wantDefault: true, wantLists: 1},
		{name: "explicit non-default class", spec: new("silver"), wantLists: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := newStorageClient(t, scheme, nil,
				storageTenant("solar", &api.DefaultAllowedListSpec{
					Default: "gold",
					Exact:   []string{"gold", "silver"},
				}, "solar"),
				storageClass("silver", nil),
			)

			pvc := &corev1.PersistentVolumeClaim{
				Name: "data", Namespace: "solar",
				Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: tc.spec},
			}
			if tc.annotation != nil {
				pvc.Annotations = map[string]string{corev1.BetaStorageClassAnnotation: *tc.annotation}
			}

			raw, err := json.Marshal(pvc)
			if err != nil {
				t.Fatal(err)
			}

			response := mutatePVCDefaults(context.Background(), admission.Request{
				Operation: admissionv1.Create,
				Namespace: "solar",
				Object:    runtime.RawExtension{Raw: raw}}, c, admission.NewDecoder(scheme), "solar")

			if lists := c.lists.Load(); lists != int64(tc.wantLists) {
				t.Fatalf("tenant lists = %d, want %d", lists, tc.wantLists)
			}

			if tc.annotation != nil && c.gets.Load() != 0 {
				t.Fatalf("annotated claims must skip lookups, got %d gets", c.gets.Load())
			}

			if !tc.wantDefault {
				if response != nil {
					t.Fatalf("response = %#v, want nil", response)
				}

				return
			}

			if response == nil || !response.Allowed {
				t.Fatalf("response = %#v, want a patch", response)
			}

			for _, patch := range response.Patches {
				if patch.Path == "/spec/storageClassName" && patch.Value == "gold" {
					return
				}
			}

			t.Fatalf("patches = %#v, want spec.storageClassName set to the Tenant default", response.Patches)
		})
	}
}
