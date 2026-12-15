// SPDX-License-Identifier: Apache-2.0
// Copyright 2021 Open Networking Foundation
package pfcpiface

import (
	"errors"
	"fmt"

	"github.com/wmnsk/go-pfcp/ie"
)

var (
	errNotFound         = errors.New("not found")
	errInvalidArgument  = errors.New("invalid argument")
	errInvalidOperation = errors.New("invalid operation")
	errFailed           = errors.New("failed")
	errUnsupported      = errors.New("unsupported")
	// errUnconfirmed is an operation the datapath did not answer, so whether it took effect
	// is unknown.
	errUnconfirmed = errors.New("not confirmed by the datapath")
)

func ErrUnsupported(what string, value any) error {
	return fmt.Errorf("%s=%v %w", what, value, errUnsupported)
}

func ErrNotFound(what string) error {
	return fmt.Errorf("%s %w", what, errNotFound)
}

func ErrNotFoundWithParam(what string, paramName string, paramValue any) error {
	return fmt.Errorf("%s %w with %s=%v", what, errNotFound, paramName, paramValue)
}

func ErrInvalidOperation(operation any) error {
	return fmt.Errorf("%w: %v", errInvalidOperation, operation)
}

func ErrInvalidArgument(name string, value any) error {
	return fmt.Errorf("%w '%s': %v", errInvalidArgument, name, value)
}

func ErrInvalidArgumentWithReason(name string, value any, reason string) error {
	return fmt.Errorf("%w '%s'=%v (%s)", errInvalidArgument, name, value, reason)
}

func ErrOperationFailedWithReason(operation any, reason string) error {
	return fmt.Errorf("%v %w due to: : %s", operation, errFailed, reason)
}

func ErrOperationFailedWithParam(operation any, paramName string, paramValue any) error {
	return fmt.Errorf("'%v' %w for %s=%v", operation, errFailed, paramName, paramValue)
}

// invalidIE is an IE a request is refused for: missing, when the IE is mandatory, or
// present and impossible to decode. TS 29.244 clause 7.6 answers the first with "Mandatory
// IE missing" and the second with "Mandatory IE incorrect", each with the type of the IE as
// the Offending IE.
type invalidIE struct {
	ieType  uint16
	missing bool
	err     error
}

func (e *invalidIE) Error() string {
	if e.missing {
		return fmt.Sprintf("mandatory IE type %d missing: %v", e.ieType, e.err)
	}

	return fmt.Sprintf("IE type %d incorrect: %v", e.ieType, e.err)
}

func (e *invalidIE) Unwrap() error { return e.err }

// ruleNotFound is an update or removal of a rule the session does not hold. TS 29.244
// clause 6.3.3.3 has the request rejected; it is answered "Rule creation/modification
// Failure" with the rule as the Failed Rule ID (Table 7.5.5.1-1). It is an errNotFound.
type ruleNotFound struct {
	ruleType uint8 // ie.RuleIDType*
	ruleID   uint32
}

var ruleTypeName = map[uint8]string{
	ie.RuleIDTypePDR: "PDR",
	ie.RuleIDTypeFAR: "FAR",
	ie.RuleIDTypeQER: "QER",
	ie.RuleIDTypeURR: "URR",
	ie.RuleIDTypeBAR: "BAR",
}

func (e *ruleNotFound) Error() string {
	name, ok := ruleTypeName[e.ruleType]
	if !ok {
		name = fmt.Sprintf("rule of type %d", e.ruleType)
	}

	return fmt.Sprintf("%s %d %v", name, e.ruleID, errNotFound)
}

func (e *ruleNotFound) Unwrap() error { return errNotFound }

// errMissingIE refuses a request without the mandatory IE of type ieType.
func errMissingIE(ieType uint16) error {
	return &invalidIE{ieType: ieType, missing: true, err: ie.ErrIENotFound}
}

// errIncorrectIE refuses a request whose IE of type ieType could not be decoded.
func errIncorrectIE(ieType uint16, err error) error {
	return &invalidIE{ieType: ieType, err: err}
}
