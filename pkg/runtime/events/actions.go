// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package events

const (
	ActionCordoned       string = "Cordoned"
	ActionUncordoned     string = "UnCordoned"
	ActionReconciled     string = "Reconciled"
	ActionDisassociating string = "Disassociating"

	ActionNamespaceCleanup string = "NamespaceCleanup"

	ActionMutated          string = "Mutated"
	ActionValidationDenied string = "ValidationDenied"
	ActionRuleAudit        string = "RuleAudit"

	ActionExpired       string = "Expired"
	ActionActivated     string = "Activated"
	ActionPendingReview string = "PendingReview"
	ActionApproved      string = "Approved"
	ActionDenied        string = "Denied"
)
