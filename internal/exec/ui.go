package exec

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/textfmt"
)

func ExecuteUIStep(step *model.Step, ctx *model.ExecutionContext, log Logger) (StepOutcome, error) {
	prefix := audit.BuildPrefix(nestingToAudit(ctx), step.ID)
	startTime := time.Now()
	emitStepStart(ctx, prefix, startTime, map[string]any{"title": step.Title})

	if ctx.ExternalUser != nil {
		err := fmt.Errorf("UI steps are not supported in external-user mode")
		emitUIEnd(ctx, prefix, startTime, step, "failed", "", nil, err)
		return OutcomeFailed, err
	}
	request, err := buildUIRequest(step, ctx)
	if err != nil {
		emitUIEnd(ctx, prefix, startTime, step, "failed", "", nil, err)
		return OutcomeFailed, err
	}
	request.StepPrefix = prefix
	var result model.UIStepResult
	if ctx.UIStepHandler != nil {
		result, err = ctx.UIStepHandler(&request)
	} else {
		err := fmt.Errorf("UI steps require a TTY")
		emitUIEnd(ctx, prefix, startTime, step, "failed", "", nil, err)
		return OutcomeFailed, err
	}
	if err != nil {
		emitUIEnd(ctx, prefix, startTime, step, "failed", "", nil, err)
		return OutcomeFailed, err
	}
	// The document may have been edited while the step waited, so the
	// decision is recorded against the revision present when it was made.
	document, err := documentEvidence(request.Document, result)
	if err != nil {
		emitUIEnd(ctx, prefix, startTime, step, "failed", "", nil, err)
		return OutcomeFailed, err
	}
	if result.Canceled {
		emitUIEnd(ctx, prefix, startTime, step, string(OutcomeAborted), result.Outcome, document, nil)
		return OutcomeAborted, nil
	}
	if step.OutcomeCapture != "" {
		value := model.NewCapturedString(result.Outcome)
		ctx.CapturedVariables[step.OutcomeCapture] = value
		recordPullRequestCapture(ctx, step.ID, step.OutcomeCapture, value)
	}
	if step.Capture != "" {
		value := model.NewCapturedMap(result.Inputs)
		ctx.CapturedVariables[step.Capture] = value
		recordPullRequestCapture(ctx, step.ID, step.Capture, value)
	}
	log.Printf("  ui outcome: %s\n", result.Outcome)
	emitUIEnd(ctx, prefix, startTime, step, "success", result.Outcome, document, nil)
	return OutcomeSuccess, nil
}

// documentEvidence identifies a UI step's document for the audit log by path
// and content hash: the hash of the revision the UI checked, else of the file
// now. It returns nil when the step names no document. Only an approval
// needs the hash: any other decision is recorded without it when the file
// cannot be read.
func documentEvidence(path string, result model.UIStepResult) (map[string]any, error) {
	if path == "" {
		return nil, nil
	}
	evidence := map[string]any{"document": path}
	if result.DocumentSHA256 != "" {
		evidence["document_sha256"] = result.DocumentSHA256
		return evidence, nil
	}
	sum, err := hashFile(path)
	if err != nil {
		if !result.Canceled && result.Outcome == model.UIApproveOutcome {
			return nil, fmt.Errorf("document %s: %w", path, err)
		}
		return evidence, nil
	}
	evidence["document_sha256"] = sum
	return evidence, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- the workflow's declared document, used as named so it cannot be redirected.
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func emitUIEnd(ctx *model.ExecutionContext, prefix string, startTime time.Time, step *model.Step, outcome, uiOutcome string, document map[string]any, err error) {
	data := map[string]any{}
	if uiOutcome != "" {
		data["ui_outcome"] = uiOutcome
	}
	for key, value := range document {
		data[key] = value
	}
	if err != nil {
		data["error"] = err.Error()
		RecordPreStartFailure(ctx, step, prefix, err)
	}
	emitStepEnd(ctx, prefix, startTime, outcome, data, step)
}

func buildUIRequest(step *model.Step, ctx *model.ExecutionContext) (model.UIStepRequest, error) {
	title, err := textfmt.InterpolateTyped(step.Title, ctx.Params, ctx.CapturedVariables, ctx.BuiltinVarsForStep(step.ID))
	if err != nil {
		return model.UIStepRequest{}, err
	}
	title = textfmt.StripANSI(title)
	body, err := textfmt.InterpolateTyped(step.Body, ctx.Params, ctx.CapturedVariables, ctx.BuiltinVarsForStep(step.ID))
	if err != nil {
		return model.UIStepRequest{}, err
	}
	body = textfmt.StripANSI(body)
	inputs := make([]model.UIInput, len(step.Inputs))
	for i, input := range step.Inputs {
		inputs[i] = input
		prompt, err := textfmt.InterpolateTyped(input.Prompt, ctx.Params, ctx.CapturedVariables, ctx.BuiltinVarsForStep(step.ID))
		if err != nil {
			return model.UIStepRequest{}, fmt.Errorf("inputs[%d].prompt: %w", i, err)
		}
		inputs[i].Prompt = textfmt.StripANSI(prompt)
		options, err := resolveUIOptions(input.Options, ctx)
		if err != nil {
			return model.UIStepRequest{}, fmt.Errorf("inputs[%d].options: %w", i, err)
		}
		if len(options) == 0 {
			return model.UIStepRequest{}, fmt.Errorf("no options available for %s", input.ID)
		}
		for j := range options {
			options[j] = textfmt.StripANSI(options[j])
		}
		inputs[i].Options = options
	}
	actions := make([]model.UIAction, len(step.Actions))
	for i, action := range step.Actions {
		label, err := textfmt.InterpolateTyped(action.Label, ctx.Params, ctx.CapturedVariables, ctx.BuiltinVarsForStep(step.ID))
		if err != nil {
			return model.UIStepRequest{}, fmt.Errorf("actions[%d].label: %w", i, err)
		}
		actions[i] = model.UIAction{Label: textfmt.StripANSI(label), Outcome: action.Outcome}
	}
	document, err := resolveUIDocument(step, ctx)
	if err != nil {
		return model.UIStepRequest{}, err
	}
	return model.UIStepRequest{StepID: step.ID, Title: title, Body: body, Document: document, Actions: actions, Inputs: inputs}, nil
}

// resolveUIDocument interpolates a UI step's document and resolves a relative
// path against the run's working directory. The path is used as named, never
// trimmed or cleaned, so it cannot come to name a different file; displays
// sanitize it. The document must exist: a missing file cannot be offered for
// approval.
func resolveUIDocument(step *model.Step, ctx *model.ExecutionContext) (string, error) {
	if step.Document == "" {
		return "", nil
	}
	path, err := textfmt.InterpolateTyped(step.Document, ctx.Params, ctx.CapturedVariables, ctx.BuiltinVarsForStep(step.ID))
	if err != nil {
		return "", fmt.Errorf("document: %w", err)
	}
	if path == "" {
		return "", fmt.Errorf("document: resolved to an empty path")
	}
	if !filepath.IsAbs(path) {
		dir := ctx.WorkingDir
		if dir == "" {
			if dir, err = os.Getwd(); err != nil {
				return "", fmt.Errorf("document %s: %w", path, err)
			}
		}
		path = dir + string(filepath.Separator) + path
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("document %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("document %s: not a regular file", path)
	}
	return path, nil
}

func resolveUIOptions(options []string, ctx *model.ExecutionContext) ([]string, error) {
	if len(options) == 1 && strings.HasPrefix(options[0], "{{") && strings.HasSuffix(options[0], "}}") {
		raw, err := textfmt.ResolveTypedValue(options[0], ctx.CapturedVariables)
		if err == nil {
			if raw.Kind != model.CaptureList {
				return nil, fmt.Errorf("single-select options must resolve to a list of strings")
			}
			return append([]string(nil), raw.List...), nil
		}
	}
	resolved := make([]string, len(options))
	for i, option := range options {
		value, err := textfmt.InterpolateTyped(option, ctx.Params, ctx.CapturedVariables, ctx.BuiltinVars())
		if err != nil {
			return nil, err
		}
		resolved[i] = value
	}
	return resolved, nil
}
