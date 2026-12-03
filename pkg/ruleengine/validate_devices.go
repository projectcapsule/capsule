// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package ruleengine

import (
	"fmt"

	"github.com/projectcapsule/capsule/pkg/api/rules"
)

func validateDeviceRules(index int, devices rules.NamespaceRuleEnforceDevicesBody) error {
	return validateClassMatches(fmt.Sprintf("rules[%d].enforce.devices.classes.device", index), devices.Classes.Device)
}
