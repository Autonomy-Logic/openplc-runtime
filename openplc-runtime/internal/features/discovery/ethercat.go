// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package discovery

import (
	"fmt"
	"regexp"
	"unicode/utf8"
)

// MaxInterfaceNameLength is IFNAMSIZ - 1.
const MaxInterfaceNameLength = 15

// Python's "$" also matches before a final newline, hence the optional "\n".
var (
	interfaceNamePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*\n?$`)
	npfDevicePattern     = regexp.MustCompile(`^\\Device\\NPF_(\{[0-9A-Fa-f-]{36}\}|Loopback)\n?$`)
)

// validateInterfaceName is ethercat_discovery._validate_interface_name; errTypeError for a non-string.
func validateInterfaceName(value any) (string, error) {
	if !truthy(value) {
		return "Interface name cannot be empty", nil
	}
	name, ok := value.(string)
	if !ok {
		return "", errTypeError
	}
	if npfDevicePattern.MatchString(name) {
		return "", nil
	}
	if utf8.RuneCountInString(name) > MaxInterfaceNameLength {
		return fmt.Sprintf("Interface name too long (max %d chars)", MaxInterfaceNameLength), nil
	}
	if !interfaceNamePattern.MatchString(name) {
		return "Invalid interface name format", nil
	}
	return "", nil
}

// ValidationResult is EtherCATValidationResult.
type ValidationResult struct {
	Valid    bool
	Errors   []string
	Warnings []string
}

// validateConfig is ethercat_discovery.validate_config over a decoded body; errTypeError where
// Python raises.
func validateConfig(config any) (ValidationResult, error) {
	errs, warnings := []string{}, []string{}
	fail := func(err error) (ValidationResult, error) { return ValidationResult{}, err }

	if ok, err := contains(config, "interface"); err != nil {
		return fail(err)
	} else if !ok {
		errs = append(errs, "Missing required field: 'interface'")
	}

	hasSlaves, err := contains(config, "slaves")
	if err != nil {
		return fail(err)
	}
	if !hasSlaves {
		errs = append(errs, "Missing required field: 'slaves'")
	} else {
		raw, err := item(config, "slaves")
		if err != nil {
			return fail(err)
		}
		slaves, isList := raw.([]any)
		switch {
		case !isList:
			errs = append(errs, "Field 'slaves' must be a list")
		case len(slaves) == 0:
			warnings = append(warnings, "No slaves configured")
		default:
			for i, slave := range slaves {
				prefix := fmt.Sprintf("slaves[%d]", i)
				e, w, err := validateSlave(prefix, slave)
				if err != nil {
					return fail(err)
				}
				errs, warnings = append(errs, e...), append(warnings, w...)
			}
		}
	}

	hasCycle, err := contains(config, "cycle_time_ms")
	if err != nil {
		return fail(err)
	}
	if hasCycle {
		cycle, err := item(config, "cycle_time_ms")
		if err != nil {
			return fail(err)
		}
		if n, isInt := pyInt(cycle, true); isInt {
			if n.Sign() <= 0 {
				errs = append(errs, "'cycle_time_ms' must be a positive number")
			}
		} else if f, isFloat := pyFloat(cycle); !isFloat || f <= 0 {
			errs = append(errs, "'cycle_time_ms' must be a positive number")
		} else if f < 1 {
			warnings = append(warnings, "'cycle_time_ms' < 1ms may not be achievable without PREEMPT_RT kernel")
		}
	}
	return ValidationResult{Valid: len(errs) == 0, Errors: errs, Warnings: warnings}, nil
}

func validateSlave(prefix string, slave any) (errs, warnings []string, err error) {
	hasPosition, err := contains(slave, "position")
	if err != nil {
		return nil, nil, err
	}
	if !hasPosition {
		errs = append(errs, prefix+": Missing required field 'position'")
	} else {
		position, err := item(slave, "position")
		if err != nil {
			return nil, nil, err
		}
		if n, ok := pyInt(position, true); !ok || n.Sign() <= 0 {
			errs = append(errs, prefix+": 'position' must be a positive integer")
		}
	}
	for _, field := range []string{"vendor_id", "product_code"} {
		ok, err := contains(slave, field)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			warnings = append(warnings, fmt.Sprintf("%s: Missing '%s' - device matching may fail", prefix, field))
		}
	}
	hasPDO, err := contains(slave, "pdo_mapping")
	if err != nil || !hasPDO {
		return errs, warnings, err
	}
	pdo, err := item(slave, "pdo_mapping")
	if err != nil {
		return nil, nil, err
	}
	for _, direction := range []string{"inputs", "outputs"} {
		has, err := contains(pdo, direction)
		if err != nil {
			return nil, nil, err
		}
		if !has {
			continue
		}
		entries, err := getOr(pdo, direction, []any{})
		if err != nil {
			return nil, nil, err
		}
		list, err := iterate(entries)
		if err != nil {
			return nil, nil, err
		}
		for j, entry := range list {
			hasAddress, err := contains(entry, "address")
			if err != nil {
				return nil, nil, err
			}
			if !hasAddress {
				errs = append(errs, fmt.Sprintf("%s.pdo_mapping.%s[%d]: Missing 'address'", prefix, direction, j))
			}
		}
	}
	return errs, warnings, nil
}
