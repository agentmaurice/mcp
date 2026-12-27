package shared

import (
	"net/url"
	"regexp"
	"strings"
)

type ProcedureStep struct {
	Action   string `json:"action"`
	Target   string `json:"target,omitempty"`
	Role     string `json:"role,omitempty"`
	Value    string `json:"value,omitempty"`
	Expected string `json:"expected,omitempty"`
}

type Procedure struct {
	Version int             `json:"version,omitempty"`
	Origin  string          `json:"origin,omitempty"`
	Steps   []ProcedureStep `json:"steps"`
}

type ProcedureRequest struct {
	Mode      string            `json:"mode"`
	Ref       string            `json:"ref,omitempty"`
	Procedure Procedure         `json:"procedure"`
	Params    map[string]string `json:"params,omitempty"`
}

type ProcedureResult struct {
	Completed int        `json:"completed"`
	Procedure *Procedure `json:"procedure,omitempty"`
}

var (
	procedureRefPattern   = regexp.MustCompile(`^@e[1-9][0-9]*$`)
	procedureParamPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,48}$`)
)

// Validate checks the full plan before it can have any browser side effects.
func (r ProcedureRequest) Validate() error {
	switch r.Mode {
	case "record":
		if !procedureRefPattern.MatchString(r.Ref) {
			return ErrValidation("record ref is required")
		}
		if r.Procedure.Version != 0 || r.Procedure.Origin != "" {
			return ErrValidation("record procedure metadata is invalid")
		}
		return validateProcedureSteps(r.Procedure.Steps, r.Params, false)
	case "replay":
		if r.Ref != "" {
			return ErrValidation("replay ref is not allowed")
		}
		if r.Procedure.Version != 1 {
			return ErrValidation("replay procedure version is invalid")
		}
		if !validProcedureOrigin(r.Procedure.Origin) {
			return ErrValidation("replay procedure origin is invalid")
		}
		return validateProcedureSteps(r.Procedure.Steps, r.Params, true)
	default:
		return ErrValidation("procedure mode is invalid")
	}
}

func validProcedureOrigin(origin string) bool {
	if strings.ContainsAny(origin, "?#") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u == nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return u.Path == "" && u.RawPath == ""
}

func validateProcedureSteps(steps []ProcedureStep, params map[string]string, replay bool) error {
	if len(steps) < 2 || len(steps) > 12 {
		return ErrValidation("procedure step count is invalid")
	}
	if !isAction(steps[0].Action) || !isAssertion(steps[len(steps)-1].Action) {
		return ErrValidation("procedure boundaries are invalid")
	}
	if len(params) == 0 {
		return ErrValidation("procedure params are required")
	}
	used := make(map[string]struct{})
	for _, step := range steps {
		if err := validateProcedureStep(step, used, replay); err != nil {
			return err
		}
	}
	for key, value := range params {
		if !procedureParamPattern.MatchString(key) {
			return ErrValidation("procedure parameter name is invalid")
		}
		if strings.TrimSpace(value) == "" || len(value) > 512 {
			return ErrValidation("procedure parameter value is invalid")
		}
		if _, ok := used[key]; !ok {
			return ErrValidation("procedure parameter is unused")
		}
	}
	for key := range used {
		if _, ok := params[key]; !ok {
			return ErrValidation("procedure parameter is missing")
		}
	}
	return nil
}

func validateProcedureStep(step ProcedureStep, used map[string]struct{}, replay bool) error {
	switch step.Action {
	case "click":
		if replay && !ProcedureRoleAllowed(step.Action, step.Role) {
			return ErrValidation("click role is invalid")
		}
		if !replay && step.Role != "" {
			return ErrValidation("record roles are not allowed")
		}
		if step.Target == "" || step.Value != "" || step.Expected != "" {
			return ErrValidation("click step fields are invalid")
		}
		if !addProcedureParam(step.Target, used) {
			return ErrValidation("procedure parameter name is invalid")
		}
	case "fill":
		if replay && !ProcedureRoleAllowed(step.Action, step.Role) {
			return ErrValidation("fill role is invalid")
		}
		if !replay && step.Role != "" {
			return ErrValidation("record roles are not allowed")
		}
		if step.Target == "" || step.Value == "" || step.Expected != "" {
			return ErrValidation("fill step fields are invalid")
		}
		if !addProcedureParam(step.Target, used) || !addProcedureParam(step.Value, used) {
			return ErrValidation("procedure parameter name is invalid")
		}
	case "assert_text", "assert_url":
		if step.Role != "" || step.Target != "" || step.Value != "" || step.Expected == "" {
			return ErrValidation("assertion step fields are invalid")
		}
		if !addProcedureParam(step.Expected, used) {
			return ErrValidation("procedure parameter name is invalid")
		}
	default:
		return ErrValidation("procedure action is invalid")
	}
	return nil
}

// ProcedureRoleAllowed limits the target roles a recording can capture and replay.
func ProcedureRoleAllowed(action, role string) bool {
	switch action {
	case "click":
		return role == "button" || role == "link"
	case "fill":
		return role == "textbox" || role == "searchbox" || role == "combobox"
	default:
		return false
	}
}

func isAction(action string) bool { return action == "click" || action == "fill" }

func isAssertion(action string) bool { return action == "assert_text" || action == "assert_url" }

func addProcedureParam(name string, used map[string]struct{}) bool {
	if procedureParamPattern.MatchString(name) {
		used[name] = struct{}{}
		return true
	}
	return false
}
