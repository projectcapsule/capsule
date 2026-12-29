// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package configuration

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	capsuleapi "github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
)

// capsuleConfiguration is the Capsule Configuration retrieval mode
// using a closure that provides the desired configuration.
type capsuleConfiguration struct {
	retrievalFn func() *capsulev1beta2.CapsuleConfiguration
	rest        *rest.Config
	client      client.Client
}

const informerConfigurationReadTimeout = 25 * time.Millisecond

func DefaultCapsuleConfiguration() capsulev1beta2.CapsuleConfigurationSpec {
	d, _ := time.ParseDuration("1h")

	return capsulev1beta2.CapsuleConfigurationSpec{
		Users: []rbac.UserSpec{
			{
				Name: "projectcapsule.dev",
				Kind: rbac.GroupOwner,
			},
		},
		CacheInvalidation: metav1.Duration{
			Duration: d,
		},
		RBAC: &capsulev1beta2.RBACConfiguration{
			DeleterClusterRole:     "capsule-namespace-deleter",
			ProvisionerClusterRole: "capsule-namespace-provisioner",
		},
		ForceTenantPrefix:              false,
		ProtectedNamespaceRegexpString: "",
	}
}

func NewCapsuleConfiguration(ctx context.Context, c client.Client, reader client.Reader, rest *rest.Config, name string) Configuration {
	return &capsuleConfiguration{
		client: c,
		rest:   rest,
		retrievalFn: func() *capsulev1beta2.CapsuleConfiguration {
			cfg := &capsulev1beta2.CapsuleConfiguration{}
			key := types.NamespacedName{Name: name}

			// Configuration accessors are used repeatedly within admission
			// requests. Prefer the manager's informer-backed client so each
			// accessor does not become a live API/etcd read. The direct reader
			// remains the authoritative fallback while the informer is
			// starting or has not observed a newly created configuration yet.
			cacheCtx, cancel := context.WithTimeout(ctx, informerConfigurationReadTimeout)
			cacheErr := c.Get(cacheCtx, key, cfg)

			cancel()

			if cacheErr == nil {
				return cfg
			}

			directErr := reader.Get(ctx, key, cfg)
			if directErr == nil {
				return cfg
			}

			if !apierrors.IsNotFound(directErr) {
				panic(errors.Wrap(directErr, "cannot retrieve Capsule configuration with name "+name))
			}

			// The direct reader is authoritative and reported NotFound.
			// Ignore the failed cached read and create the default configuration.
			cfg = &capsulev1beta2.CapsuleConfiguration{
				Name: name,
				Spec: DefaultCapsuleConfiguration(),
			}

			if err := c.Create(ctx, cfg); err != nil {
				if apierrors.IsAlreadyExists(err) {
					if err := reader.Get(ctx, key, cfg); err != nil {
						panic(errors.Wrap(err, "configuration created concurrently but cannot be retrieved"))
					}

					return cfg
				}

				panic(errors.Wrap(err, "cannot create Capsule configuration with name "+name))
			}

			return cfg
		},
	}
}

func (c *capsuleConfiguration) GetConfigObject() *capsulev1beta2.CapsuleConfiguration {
	return c.retrievalFn()
}

func (c *capsuleConfiguration) ProtectedNamespaceRegexp() (*regexp.Regexp, error) {
	expr := c.retrievalFn().Spec.ProtectedNamespaceRegexpString
	if len(expr) == 0 {
		return nil, nil //nolint:nilnil
	}

	r, err := regexp.Compile(expr)
	if err != nil {
		return nil, errors.Wrap(err, "Cannot compile the protected namespace regexp")
	}

	return r, nil
}

func (c *capsuleConfiguration) ForceTenantPrefix() bool {
	return c.retrievalFn().Spec.ForceTenantPrefix
}

func (c *capsuleConfiguration) TLSSecretName() (name string) {
	return c.retrievalFn().Spec.CapsuleResources.TLSSecretName
}

func (c *capsuleConfiguration) EnableTLSConfiguration() bool {
	return c.retrievalFn().Spec.EnableTLSReconciler
}

func (c *capsuleConfiguration) AllowServiceAccountPromotion() bool {
	return c.retrievalFn().Spec.AllowServiceAccountPromotion
}

func (c *capsuleConfiguration) MutatingWebhookConfigurationName() (name string) {
	return string(c.retrievalFn().Spec.Admission.Mutating.Name)
}

func (c *capsuleConfiguration) TenantCRDName() string {
	return TenantCRDName
}

func (c *capsuleConfiguration) ValidatingWebhookConfigurationName() (name string) {
	return string(c.retrievalFn().Spec.Admission.Validating.Name)
}

//nolint:staticcheck
func (c *capsuleConfiguration) UserGroups() []string {
	return append(c.retrievalFn().Spec.UserGroups, c.retrievalFn().Spec.Users.GetByKinds([]rbac.OwnerKind{rbac.GroupOwner})...)
}

//nolint:staticcheck
func (c *capsuleConfiguration) UserNames() []string {
	return append(c.retrievalFn().Spec.UserNames, c.retrievalFn().Spec.Users.GetByKinds([]rbac.OwnerKind{rbac.UserOwner})...)
}

func (c *capsuleConfiguration) ServiceAccounts() []string {
	return c.retrievalFn().Spec.Users.GetByKinds([]rbac.OwnerKind{rbac.ServiceAccountOwner})
}

func (c *capsuleConfiguration) Users() rbac.UserListSpec {
	out := rbac.UserListSpec{}

	for _, user := range c.UserNames() {
		// Old Spec.UserNames may contain ServiceAccount usernames.
		// If SplitUsername succeeds, the value is a ServiceAccount.
		_, _, err := serviceaccount.SplitUsername(user)
		if err == nil {
			out.Upsert(rbac.UserSpec{
				Kind: rbac.ServiceAccountOwner,
				Name: user,
			})

			continue
		}

		out.Upsert(rbac.UserSpec{
			Kind: rbac.UserOwner,
			Name: user,
		})
	}

	for _, user := range c.ServiceAccounts() {
		out.Upsert(rbac.UserSpec{
			Kind: rbac.ServiceAccountOwner,
			Name: user,
		})
	}

	for _, group := range c.UserGroups() {
		out.Upsert(rbac.UserSpec{
			Kind: rbac.GroupOwner,
			Name: group,
		})
	}

	return out
}

func (c *capsuleConfiguration) GetUsersByStatus() rbac.UserListSpec {
	return c.retrievalFn().Status.Users
}

func (c *capsuleConfiguration) IgnoreUserWithGroups() []string {
	return c.retrievalFn().Spec.IgnoreUserWithGroups
}

func (c *capsuleConfiguration) ForbiddenUserNodeLabels() *capsuleapi.ForbiddenListSpec {
	if c.retrievalFn().Spec.NodeMetadata == nil {
		return nil
	}

	return &c.retrievalFn().Spec.NodeMetadata.ForbiddenLabels
}

func (c *capsuleConfiguration) ForbiddenUserNodeAnnotations() *capsuleapi.ForbiddenListSpec {
	if c.retrievalFn().Spec.NodeMetadata == nil {
		return nil
	}

	return &c.retrievalFn().Spec.NodeMetadata.ForbiddenAnnotations
}

func (c *capsuleConfiguration) Administrators() rbac.UserListSpec {
	return c.retrievalFn().Spec.Administrators
}

func (c *capsuleConfiguration) Admission() capsulev1beta2.DynamicAdmission {
	return c.retrievalFn().Spec.Admission
}

func (c *capsuleConfiguration) Events() capsulev1beta2.EventsConfiguration {
	return c.retrievalFn().Spec.Events
}

func (c *capsuleConfiguration) RBAC() *capsulev1beta2.RBACConfiguration {
	return c.retrievalFn().Spec.RBAC
}

func (c *capsuleConfiguration) CacheInvalidation() metav1.Duration {
	return c.retrievalFn().Spec.CacheInvalidation
}

func (c *capsuleConfiguration) NamespaceCleanup() capsulev1beta2.NamespaceCleanupConfiguration {
	return c.retrievalFn().Spec.NamespaceCleanup
}

// NamespaceCleanupGracePeriod resolves the configured grace period, falling back to
// DefaultNamespaceCleanupGracePeriod when unset. A negative value, which the CRD
// rejects, is treated as zero.
func NamespaceCleanupGracePeriod(cfg capsulev1beta2.NamespaceCleanupConfiguration) time.Duration {
	if cfg.GracePeriod == nil {
		return DefaultNamespaceCleanupGracePeriod
	}

	return max(cfg.GracePeriod.Duration, 0)
}

// NamespaceCleanupForcesFinalizerRemoval resolves the configured switch, falling
// back to DefaultForceFinalizerRemoval when unset.
func NamespaceCleanupForcesFinalizerRemoval(cfg capsulev1beta2.NamespaceCleanupConfiguration) bool {
	if cfg.ForceFinalizerRemoval == nil {
		return DefaultForceFinalizerRemoval
	}

	return *cfg.ForceFinalizerRemoval
}

// NamespaceCleanupWarning returns the warning for administrators about cfg, or an empty string.
func NamespaceCleanupWarning(cfg capsulev1beta2.NamespaceCleanupConfiguration) string {
	if len(cfg.RetainedFinalizers) == 0 {
		return ""
	}

	if cfg.ForceFinalizerRemoval == nil {
		return ForceFinalizerRemovalDefaultWarning
	}

	if !*cfg.ForceFinalizerRemoval {
		return RetainedFinalizersIgnoredWarning
	}

	return ""
}

func (c *capsuleConfiguration) ServiceAccountClientProperties() capsulev1beta2.ServiceAccountClient {
	return c.retrievalFn().Spec.Impersonation
}

func (c *capsuleConfiguration) ServiceAccountClient(ctx context.Context) (*rest.Config, error) {
	return ServiceAccountRESTConfig(ctx, c.client, c.rest, c.ServiceAccountClientProperties())
}

// ServiceAccountRESTConfig applies an immutable transport snapshot to the base
// credentials. Callers that identify a client by its properties must use that
// same snapshot here, rather than reloading mutable configuration during setup.
func ServiceAccountRESTConfig(ctx context.Context, reader client.Client, base *rest.Config, props capsulev1beta2.ServiceAccountClient) (*rest.Config, error) {
	if base == nil {
		return nil, fmt.Errorf("base serviceaccount REST configuration is unavailable")
	}

	cfg := rest.CopyConfig(base)

	if props.Endpoint != "" {
		cfg.Host = props.Endpoint
	}

	if props.SkipTLSVerify {
		cfg.Insecure = true
		cfg.CAData = nil
		cfg.CAFile = ""

		return cfg, nil
	}

	if props.CASecretName != "" {
		if reader == nil {
			return nil, fmt.Errorf("CA Secret reader is unavailable")
		}

		namespace := props.CASecretNamespace
		if namespace == "" {
			namespace = meta.RFC1123SubdomainName(os.Getenv("NAMESPACE"))
		}

		caData, err := fetchCACertFromSecret(
			ctx,
			reader,
			namespace.String(),
			props.CASecretName.String(),
			props.CASecretKey,
		)
		if err != nil {
			return nil, fmt.Errorf("could not fetch CA cert: %w", err)
		}

		cfg.CAData = caData
		cfg.CAFile = ""
	}

	return cfg, nil
}
