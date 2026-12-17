# Compatibility for existing developer commands; Devbox and Task own the toolchain.
.DEFAULT_GOAL := all
.EXPORT_ALL_VARIABLES:

TASK_TARGETS := all bench-controllers controller-dev-idea-run-config controller-dev-start deploy-enterprise deploy-enterprise-prerelease dev-build dev-cluster dev-destroy dev-install-deps dev-install-deps-openshift dev-install-grafana-operator-crds dev-install-gw-api-crds dev-install-prometheus-crds dev-install-snapshot-crds dev-setup dev-setup-argocd dev-setup-capsule dev-setup-cert-manager dev-setup-flux-handoff dev-setup-fluxcd dev-setup-fluxcd-openshift dev-setup-monitoring dev-setup-openshift-specifics docker-build-capsule-trace e2e-build e2e-build-openshift e2e-destroy e2e-exec e2e-exec-config e2e-exec-parallel e2e-install e2e-install-openshift e2e-load-image e2e-load-image-openshift e2e-openshift enterprise-chart enterprise-prerelease enterprise-release generate gofix goimports golint golint-fix helm-docs helm-lint helm-schema helm-test helm-test-exec ko-build-all ko-build-capsule ko-login ko-publish-all ko-publish-capsule lint-zizmor lint-zizmor-fix manager manifests mocks run seccomp select-laptop-host-ip setup-monitoring test test-clean test-release trace-e2e trace-install trace-unit wait-for-helmreleases
TASK_TARGETS += e2e license-headers
.PHONY: help $(TASK_TARGETS)

help:
	@devbox run -- task --list

$(TASK_TARGETS):
	@devbox run -- task $@
