package transport

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// validateAdmissionFields 逐操作核对字段集合、标识形态与定点／整数边界。
func validateAdmissionFields(op string, fields map[string]json.RawMessage) int {
	switch op {
	case mergedAdmissionOp:
		return validateMergedAdmission(fields)
	case "reserveInvocation":
		return validateReserveInput(fields)
	case "admitInvocation":
		return validateSimpleIDs(fields, "reservation_id", "dispatch_id")
	case "settleInvocation":
		return validateSettlement(fields)
	case releaseOp:
		return validateOptionalID(fields, "evidence_ref")
	case "reconcileInvocation":
		return validateReason(fields)
	default:
		return specconst.CodeInternal
	}
}

// exactFields 要求字段集合与 required 完全一致，天然拒绝未知字段与缺参。
func exactFields(fields map[string]json.RawMessage, required ...string) bool {
	if len(fields) != len(required) {
		return false
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return false
		}
	}
	return true
}

func stringField(fields map[string]json.RawMessage, name string) (string, bool) {
	var value string
	if err := json.Unmarshal(fields[name], &value); err != nil {
		return "", false
	}
	return value, true
}

func intField(fields map[string]json.RawMessage, name string) (int64, bool) {
	var value int64
	if err := json.Unmarshal(fields[name], &value); err != nil || value < 0 ||
		value > maxAdmissionInteger {
		return 0, false
	}
	return value, true
}

func validID(value string) bool {
	return admissionID.MatchString(value) && value != "." && value != ".."
}

func validUtc(value string) bool {
	if !strings.HasSuffix(value, "Z") {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

// validateMergedAdmission 覆盖 AdmissionRequest 的 10 字段与嵌套引用约束。
func validateMergedAdmission(fields map[string]json.RawMessage) int {
	names := []string{"dispatch_id", "request_digest", "binding", "runtime_config_ref",
		"model_ref", "profile_digest", "price_version", "input_tokens",
		"max_output_tokens", "accept_before"}
	if !exactFields(fields, names...) {
		return specconst.CodeBadValue
	}
	for _, name := range []string{"dispatch_id", "price_version"} {
		value, ok := stringField(fields, name)
		if !ok || !validID(value) {
			return specconst.CodeBadValue
		}
	}
	for _, name := range []string{"request_digest", "profile_digest"} {
		value, ok := stringField(fields, name)
		if !ok || !admissionDigest.MatchString(value) {
			return specconst.CodeBadValue
		}
	}
	for _, name := range []string{"runtime_config_ref", "model_ref"} {
		var ref VersionRef
		if err := json.Unmarshal(fields[name], &ref); err != nil || !validID(ref.ID) ||
			!validID(ref.VersionID) || !admissionDigest.MatchString(ref.Digest) {
			return specconst.CodeBadValue
		}
	}
	var binding ExecutionBinding
	if err := json.Unmarshal(fields["binding"], &binding); err != nil ||
		!validID(binding.TaskID) || !validID(binding.AttemptID) || !validID(binding.ClaimID) ||
		binding.Epoch < 1 || binding.Epoch > maxAdmissionInteger {
		return specconst.CodeBadValue
	}
	_, okInput := intField(fields, "input_tokens")
	maxOutput, okMax := intField(fields, "max_output_tokens")
	accept, okAccept := stringField(fields, "accept_before")
	if !okInput || !okMax || maxOutput < 1 || !okAccept || !validUtc(accept) {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

// validateReserveInput 核对 oneOf 变体共有的 16 个字段，未知字段由 exactFields 拒绝。
func validateReserveInput(fields map[string]json.RawMessage) int {
	if len(fields) != len(reserveInputFields) {
		return specconst.CodeBadValue
	}
	for name := range fields {
		if !reserveInputFields[name] {
			return specconst.CodeBadValue
		}
	}
	digest, ok := stringField(fields, "resource_digest")
	if !ok || !admissionDigest.MatchString(digest) {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

func validateSimpleIDs(fields map[string]json.RawMessage, names ...string) int {
	if !exactFields(fields, names...) {
		return specconst.CodeBadValue
	}
	for _, name := range names {
		value, ok := stringField(fields, name)
		if !ok || !validID(value) {
			return specconst.CodeBadValue
		}
	}
	return specconst.CodeSuccess
}

func validateSettlement(fields map[string]json.RawMessage) int {
	if !exactFields(fields, "receipt_ref", "actual_units", "unit",
		"price_version", "occurred_at") {
		return specconst.CodeBadValue
	}
	for _, name := range []string{"receipt_ref", "unit", "price_version"} {
		value, ok := stringField(fields, name)
		if !ok || !validID(value) {
			return specconst.CodeBadValue
		}
	}
	units, ok := stringField(fields, "actual_units")
	occurred, okTime := stringField(fields, "occurred_at")
	if !ok || !admissionUnits.MatchString(units) || !okTime || !validUtc(occurred) {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

func validateOptionalID(fields map[string]json.RawMessage, name string) int {
	if len(fields) == 0 {
		return specconst.CodeSuccess
	}
	if !exactFields(fields, name) {
		return specconst.CodeBadValue
	}
	value, ok := stringField(fields, name)
	if !ok || !validID(value) {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

func validateReason(fields map[string]json.RawMessage) int {
	if !exactFields(fields, "reason") {
		return specconst.CodeBadValue
	}
	value, ok := stringField(fields, "reason")
	if !ok || len([]rune(value)) < 1 || len([]rune(value)) > maxReconcileReason {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}
