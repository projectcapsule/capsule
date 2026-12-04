// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package ruleengine

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/projectcapsule/capsule/pkg/api/rules"
)

func validateStorageRules(index int, storage rules.NamespaceRuleEnforceStorageBody) error {
	if len(storage.Volumes) > 64 {
		return fmt.Errorf("rules[%d].enforce.storage.volumes: at most 64 matches are supported", index)
	}

	names := make(map[string]struct{}, len(storage.Volumes))

	for i, volume := range storage.Volumes {
		path := fmt.Sprintf("rules[%d].enforce.storage.volumes[%d]", index, i)

		if volume.Name != "" {
			if errs := validation.IsDNS1123Label(volume.Name); len(errs) > 0 {
				return fmt.Errorf("%s.name: %s", path, strings.Join(errs, "; "))
			}

			if _, exists := names[volume.Name]; exists {
				return fmt.Errorf("%s.name: duplicate match name %q", path, volume.Name)
			}

			names[volume.Name] = struct{}{}
		}

		if volume.Selector == nil {
			return fmt.Errorf("%s.selector is required; use {} to explicitly match all volumes", path)
		}

		if err := validateNativePlacementSelector(path+".selector", volume.Selector); err != nil {
			return err
		}
	}

	return validateStorageClassRules(index, storage)
}

func validateStorageClassRules(index int, storage rules.NamespaceRuleEnforceStorageBody) error {
	path := fmt.Sprintf("rules[%d].enforce.storage", index)

	for _, family := range []struct {
		name    string
		matches []rules.ClassMatch
	}{
		{"storage", storage.Classes.Storage}, {"attributes", storage.Classes.Attributes}, {"snapshot", storage.Classes.Snapshot},
	} {
		if err := validateClassMatches(path+".classes."+family.name, family.matches); err != nil {
			return err
		}
	}

	return nil
}

func validateClassMatches(path string, classes []rules.ClassMatch) error {
	if len(classes) > 64 {
		return fmt.Errorf("%s: at most 64 matches are supported", path)
	}

	for i, class := range classes {
		classPath := fmt.Sprintf("%s[%d]", path, i)

		if (!class.HasNameMatch() && !class.HasSelector()) || (class.Negate && !class.HasNameMatch()) {
			return fmt.Errorf("%s is invalid: at least one of exact, exp or selector must be set; negate requires a name criterion", classPath)
		}

		if err := validateExpressionMatch(class.NameMatch(), classPath); err != nil {
			return err
		}

		for _, name := range class.Exact {
			if strings.Contains(name, "{{") {
				continue
			}

			if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
				return fmt.Errorf("%s.exact: %s", classPath, strings.Join(errs, "; "))
			}
		}

		if class.Expression != "" && strings.TrimSpace(class.Expression) == "" {
			return fmt.Errorf("%s.exp must not be blank", classPath)
		}

		if class.Selector != nil {
			if err := validateNativePlacementSelector(classPath+".selector", class.Selector); err != nil {
				return err
			}
		}
	}

	return nil
}
