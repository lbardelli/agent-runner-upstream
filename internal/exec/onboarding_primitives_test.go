package exec

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/google/go-cmp/cmp"
)

func TestExecuteScriptStepCapturesJSONArrayAsTypedList(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "emit.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '[\"claude\",\"codex\"]\\n'\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}

	ctx := model.NewRootContext(&model.RootContextOptions{WorkflowFile: filepath.Join(dir, "workflow.yaml")})
	step := model.Step{ID: "detect", Script: "emit.sh", Capture: "detected", CaptureFormat: "json"}
	runner := &mockRunner{results: []ProcessResult{{ExitCode: 0, Stdout: "[\"claude\",\"codex\"]\n"}}}
	outcome, err := ExecuteScriptStep(&step, ctx, runner, &mockLogger{})
	if err != nil {
		t.Fatalf("ExecuteScriptStep() returned error: %v", err)
	}
	if outcome != OutcomeSuccess {
		t.Fatalf("outcome = %s, want success", outcome)
	}
	got := ctx.CapturedVariables["detected"]
	want := model.CapturedValue{Kind: model.CaptureList, List: []string{"claude", "codex"}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("captured mismatch (-want +got):\n%s", diff)
	}
}

func TestExecuteScriptStepEmitsAuditEvents(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "emit.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf ok\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}

	recorder := &mockAuditLogger{}
	ctx := model.NewRootContext(&model.RootContextOptions{WorkflowFile: filepath.Join(dir, "workflow.yaml")})
	ctx.AuditLogger = recorder
	step := model.Step{ID: "detect", Script: "emit.sh", Capture: "detected"}
	runner := &mockRunner{results: []ProcessResult{{ExitCode: 0, Stdout: "ok"}}}

	outcome, err := ExecuteScriptStep(&step, ctx, runner, &mockLogger{})
	if err != nil {
		t.Fatalf("ExecuteScriptStep() returned error: %v", err)
	}
	if outcome != OutcomeSuccess {
		t.Fatalf("outcome = %s, want success", outcome)
	}
	start := findAuditEvent(recorder.events, audit.EventStepStart)
	if start == nil || start.Prefix != "[detect]" {
		t.Fatalf("expected detect step_start, got %+v", recorder.events)
	}
	end := findAuditEvent(recorder.events, audit.EventStepEnd)
	if end == nil || end.Prefix != "[detect]" || end.Data["outcome"] != "success" {
		t.Fatalf("expected successful detect step_end, got %+v", recorder.events)
	}
}

func TestExecuteScriptStepUsesValidatorMetricsCorrelation(t *testing.T) {
	stubValidatorCapabilities(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "validate.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}

	auditLog := &mockAuditLogger{}
	ctx := model.NewRootContext(&model.RootContextOptions{
		WorkflowFile: filepath.Join(dir, "workflow.yaml"),
		SessionDir:   t.TempDir(),
	})
	ctx.AuditLogger = auditLog
	runner := &nestedMetricsScriptRunner{contents: `{"schema_version":1,"invocation_id":"review-1","role":"implementation-validator","tool":"agent-validator","outcome":"success","duration_ms":25,"usage":{"status":"collected","cli":"codex","provider":"openai","model":"gpt-5.6-sol","identity":{"requested_cli":"codex","requested_model":"gpt-5.6-sol","effective_cli":"codex","effective_provider":"openai","effective_model":"gpt-5.6-sol","provider_source":"adapter","model_source":"invocation"},"tokens":{"input":7,"output":2},"token_totals":{"input":7,"output":2,"total":9},"source":"agent-validator:codex"}}` + "\n"}
	step := model.Step{ID: "validate", Script: "validate.sh", MetricsSource: "agent-validator"}

	if _, err := ExecuteScriptStep(&step, ctx, runner, &mockLogger{}); err != nil {
		t.Fatal(err)
	}
	if !hasEnvironment(runner.environment, "AGENT_RUNNER_METRICS_CONSUMER=agent-runner") || !hasEnvironment(runner.environment, "AGENT_RUNNER_METRICS_CONTEXT=") {
		t.Fatalf("script environment = %q, want metrics correlation", runner.environment)
	}
	for _, event := range auditLog.events {
		if event.Type == audit.EventNestedAgentEnd {
			t.Fatal("missing telemetry invented a nested model dispatch")
		}
	}

}

func TestExecuteScriptStepCapturesStderrBeforeReturningFailure(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "validate.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}

	ctx := model.NewRootContext(&model.RootContextOptions{WorkflowFile: filepath.Join(dir, "workflow.yaml")})
	step := model.Step{ID: "validate", Script: "validate.sh", Capture: "validator_output", CaptureStderr: true}
	runner := &mockRunner{results: []ProcessResult{{ExitCode: 1, Stdout: "validator report", Stderr: "failed check"}}}

	outcome, err := ExecuteScriptStep(&step, ctx, runner, &mockLogger{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome != OutcomeFailed {
		t.Fatalf("outcome = %s, want failed", outcome)
	}
	got := ctx.CapturedVariables["validator_output"]
	if got.Str != "validator report\n\nSTDERR:\nfailed check" {
		t.Fatalf("captured output = %q", got.Str)
	}
}

type nestedMetricsScriptRunner struct {
	mockRunner
	contents    string
	environment []string
}

func (r *nestedMetricsScriptRunner) RunScriptWithEnv(_ string, _ []byte, _ bool, _ string, environment []string) (ProcessResult, error) {
	r.environment = environment
	for _, entry := range environment {
		if path, ok := strings.CutPrefix(entry, "AGENT_RUNNER_NESTED_METRICS_PATH="); ok {
			if err := os.WriteFile(path, []byte(r.contents), 0o600); err != nil {
				return ProcessResult{}, err
			}
		}
	}
	return ProcessResult{ExitCode: 0}, nil
}

func hasEnvironment(environment []string, prefix string) bool {
	for _, entry := range environment {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

func TestExecuteScriptStepUsesDelayedPrefixForTUIRunners(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "models.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf ok\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}

	ctx := model.NewRootContext(&model.RootContextOptions{WorkflowFile: filepath.Join(dir, "workflow.yaml")})
	step := model.Step{ID: "models", Script: "models.sh"}
	runner := &scriptPrefixRunner{mockRunner: mockRunner{results: []ProcessResult{{ExitCode: 0}}}}

	outcome, err := ExecuteScriptStep(&step, ctx, runner, &mockLogger{})
	if err != nil {
		t.Fatalf("ExecuteScriptStep() returned error: %v", err)
	}
	if outcome != OutcomeSuccess {
		t.Fatalf("outcome = %s, want success", outcome)
	}
	if runner.immediatePrefix != "" {
		t.Fatalf("script step should not use immediate prefix notification, got %q", runner.immediatePrefix)
	}
	if runner.delayedPrefix != "[models]" {
		t.Fatalf("delayedPrefix = %q, want [models]", runner.delayedPrefix)
	}
	if runner.delay < 2*time.Second {
		t.Fatalf("delay = %s, want at least 2s", runner.delay)
	}
}

type scriptPrefixRunner struct {
	mockRunner
	immediatePrefix string
	delayedPrefix   string
	delay           time.Duration
}

func (r *scriptPrefixRunner) SetPrefix(prefix string) {
	r.immediatePrefix = prefix
}

func (r *scriptPrefixRunner) SetScriptPrefix(prefix string, delay time.Duration) {
	r.delayedPrefix = prefix
	r.delay = delay
}

func TestExecuteUIStepExpandsTypedListOptionsAndCapturesTypedMap(t *testing.T) {
	ctx := model.NewRootContext(&model.RootContextOptions{WorkflowFile: "workflow.yaml"})
	ctx.CapturedVariables["detected"] = model.CapturedValue{Kind: model.CaptureList, List: []string{"claude", "codex"}}
	ctx.UIStepHandler = func(req *model.UIStepRequest) (model.UIStepResult, error) {
		if len(req.Inputs) != 1 || len(req.Inputs[0].Options) != 2 || req.Inputs[0].Options[1] != "codex" {
			t.Fatalf("resolved inputs = %#v", req.Inputs)
		}
		return model.UIStepResult{Outcome: "continue", Inputs: map[string]string{"cli": "codex"}}, nil
	}

	step := model.Step{
		ID:      "pick",
		Mode:    model.ModeUI,
		Title:   "Pick",
		Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		Inputs: []model.UIInput{{
			Kind:    "single_select",
			ID:      "cli",
			Prompt:  "CLI",
			Options: []string{"{{detected}}"},
		}},
		Capture:        "choice",
		OutcomeCapture: "action",
	}
	outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{})
	if err != nil {
		t.Fatalf("ExecuteUIStep() returned error: %v", err)
	}
	if outcome != OutcomeSuccess {
		t.Fatalf("outcome = %s, want success", outcome)
	}
	if got, want := ctx.CapturedVariables["choice"], (model.CapturedValue{Kind: model.CaptureMap, Map: map[string]string{"cli": "codex"}}); !cmp.Equal(want, got) {
		t.Fatalf("choice capture mismatch (-want +got):\n%s", cmp.Diff(want, got))
	}
	if got, want := ctx.CapturedVariables["action"], (model.CapturedValue{Kind: model.CaptureString, Str: "continue"}); !cmp.Equal(want, got) {
		t.Fatalf("action capture mismatch (-want +got):\n%s", cmp.Diff(want, got))
	}
}

func TestExecuteUIStepEmitsAuditEvents(t *testing.T) {
	recorder := &mockAuditLogger{}
	ctx := model.NewRootContext(&model.RootContextOptions{WorkflowFile: "workflow.yaml"})
	ctx.AuditLogger = recorder
	var requestPrefix string
	ctx.UIStepHandler = func(req *model.UIStepRequest) (model.UIStepResult, error) {
		requestPrefix = req.StepPrefix
		return model.UIStepResult{Outcome: "continue"}, nil
	}

	step := model.Step{
		ID:             "pick",
		Mode:           model.ModeUI,
		Title:          "Pick",
		Actions:        []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		OutcomeCapture: "action",
	}
	outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{})
	if err != nil {
		t.Fatalf("ExecuteUIStep() returned error: %v", err)
	}
	if outcome != OutcomeSuccess {
		t.Fatalf("outcome = %s, want success", outcome)
	}
	start := findAuditEvent(recorder.events, audit.EventStepStart)
	if start == nil || start.Prefix != "[pick]" {
		t.Fatalf("expected pick step_start, got %+v", recorder.events)
	}
	// The run view locates the pending form's step by this prefix.
	if requestPrefix != start.Prefix {
		t.Fatalf("UI request prefix = %q, want the step_start prefix %q", requestPrefix, start.Prefix)
	}
	end := findAuditEvent(recorder.events, audit.EventStepEnd)
	if end == nil || end.Prefix != "[pick]" || end.Data["outcome"] != "success" {
		t.Fatalf("expected successful pick step_end, got %+v", recorder.events)
	}
}

func TestExecuteUIStepCanceledReturnsAborted(t *testing.T) {
	recorder := &mockAuditLogger{}
	ctx := model.NewRootContext(&model.RootContextOptions{WorkflowFile: "workflow.yaml"})
	ctx.AuditLogger = recorder
	ctx.UIStepHandler = func(req *model.UIStepRequest) (model.UIStepResult, error) {
		return model.UIStepResult{Canceled: true}, nil
	}

	step := model.Step{
		ID:      "pick",
		Mode:    model.ModeUI,
		Title:   "Pick",
		Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
	}
	outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{})
	if err != nil {
		t.Fatalf("ExecuteUIStep() returned error: %v", err)
	}
	if outcome != OutcomeAborted {
		t.Fatalf("outcome = %s, want aborted", outcome)
	}
	end := findAuditEvent(recorder.events, audit.EventStepEnd)
	if end == nil || end.Prefix != "[pick]" || end.Data["outcome"] != string(OutcomeAborted) {
		t.Fatalf("expected aborted pick step_end, got %+v", recorder.events)
	}
}

func documentApprovalStep() model.Step {
	return model.Step{
		ID:       "approve-brief",
		Mode:     model.ModeUI,
		Title:    "Approve the brief",
		Document: "{{artifact}}",
		Actions: []model.UIAction{
			{Label: "Approve", Outcome: model.UIApproveOutcome},
			{Label: "Reject", Outcome: "reject"},
		},
		OutcomeCapture: "decision",
	}
}

func TestExecuteUIStepRecordsApprovedDocumentInAudit(t *testing.T) {
	doc := filepath.Join(t.TempDir(), "brief.md")
	if err := os.WriteFile(doc, []byte("draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	approved := []byte("draft, edited before approval\n")

	recorder := &mockAuditLogger{}
	ctx := model.NewRootContext(&model.RootContextOptions{Params: map[string]string{"artifact": doc}, WorkflowFile: "test.yaml"})
	ctx.AuditLogger = recorder
	var got model.UIStepRequest
	ctx.UIStepHandler = func(req *model.UIStepRequest) (model.UIStepResult, error) {
		got = *req
		// The user edits the document while the step waits; the audit must
		// identify the revision that was approved, not the one first shown.
		if err := os.WriteFile(doc, approved, 0o600); err != nil {
			t.Fatal(err)
		}
		return model.UIStepResult{Outcome: model.UIApproveOutcome}, nil
	}

	step := documentApprovalStep()
	outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{})
	if err != nil || outcome != OutcomeSuccess {
		t.Fatalf("ExecuteUIStep() = %s, %v; want success", outcome, err)
	}
	if got.Document != doc {
		t.Fatalf("request document = %q, want %q", got.Document, doc)
	}
	if v, _ := ctx.CapturedVariables["decision"].StringValue(); v != model.UIApproveOutcome {
		t.Fatalf("decision capture = %q, want approve", v)
	}

	end := findAuditEvent(recorder.events, audit.EventStepEnd)
	if end == nil {
		t.Fatalf("no step_end in %+v", recorder.events)
	}
	sum := sha256.Sum256(approved)
	for key, want := range map[string]string{
		"ui_outcome":      model.UIApproveOutcome,
		"document":        doc,
		"document_sha256": hex.EncodeToString(sum[:]),
	} {
		if end.Data[key] != want {
			t.Errorf("step_end %s = %v, want %q", key, end.Data[key], want)
		}
	}
}

func TestExecuteUIStepResolvesRelativeDocumentFromWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "plan.md"), []byte("plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	ctx := model.NewRootContext(&model.RootContextOptions{Params: map[string]string{"artifact": "docs/plan.md"}, WorkflowFile: "test.yaml"})
	var got string
	ctx.UIStepHandler = func(req *model.UIStepRequest) (model.UIStepResult, error) {
		got = req.Document
		return model.UIStepResult{Outcome: model.UIApproveOutcome}, nil
	}
	step := documentApprovalStep()
	if outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{}); err != nil || outcome != OutcomeSuccess {
		t.Fatalf("ExecuteUIStep() = %s, %v; want success", outcome, err)
	}
	if want := filepath.Join(cwd, "docs", "plan.md"); got != want {
		t.Fatalf("request document = %q, want %q", got, want)
	}
}

func TestExecuteUIStepFailsWhenDocumentIsMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.md")
	recorder := &mockAuditLogger{}
	ctx := model.NewRootContext(&model.RootContextOptions{Params: map[string]string{"artifact": missing}, WorkflowFile: "test.yaml"})
	ctx.AuditLogger = recorder
	shown := false
	ctx.UIStepHandler = func(*model.UIStepRequest) (model.UIStepResult, error) {
		shown = true
		return model.UIStepResult{Outcome: model.UIApproveOutcome}, nil
	}

	step := documentApprovalStep()
	outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{})
	if outcome != OutcomeFailed || err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("ExecuteUIStep() = %s, %v; want failure naming %s", outcome, err, missing)
	}
	if shown {
		t.Fatal("a missing document must not be offered for approval")
	}
	if end := findAuditEvent(recorder.events, audit.EventStepEnd); end == nil || end.Data["outcome"] != "failed" || end.Data["ui_outcome"] != nil {
		t.Fatalf("want a failed step_end without an outcome, got %+v", recorder.events)
	}
}

func TestExecuteUIStepResolvesRelativeDocumentFromRunWorkingDir(t *testing.T) {
	// The process directory holds a decoy at the same relative path: the
	// run's working directory, not the process's, names the document.
	process := t.TempDir()
	t.Chdir(process)
	run := t.TempDir()
	for _, dir := range []string{process, run} {
		if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "docs", "plan.md"), []byte(dir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ctx := model.NewRootContext(&model.RootContextOptions{
		Params:       map[string]string{"artifact": "docs/plan.md"},
		WorkflowFile: "test.yaml",
		WorkingDir:   run,
	})
	var got string
	ctx.UIStepHandler = func(req *model.UIStepRequest) (model.UIStepResult, error) {
		got = req.Document
		return model.UIStepResult{Outcome: model.UIApproveOutcome}, nil
	}
	step := documentApprovalStep()
	if outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{}); err != nil || outcome != OutcomeSuccess {
		t.Fatalf("ExecuteUIStep() = %s, %v; want success", outcome, err)
	}
	if want := filepath.Join(run, "docs", "plan.md"); got != want {
		t.Fatalf("request document = %q, want %q", got, want)
	}
}

func TestExecuteUIStepUsesTheDocumentPathAsNamed(t *testing.T) {
	// Each case puts a decoy where trimming or cleaning the named path would
	// land: the step must offer, hash and record the file the path names.
	tests := []struct {
		name  string
		named string // relative to the run's working directory
		decoy string
	}{
		{name: "trailing space", named: "brief.md ", decoy: "brief.md"},
		{name: "escape sequence", named: "\x1b[1mbrief.md", decoy: "brief.md"},
		// link points at real/sub, so ".." leaves it into real, not into
		// the working directory.
		{name: "dot-dot after a symlink", named: "link/../brief.md", decoy: "brief.md"},
	}
	for _, tt := range tests {
		for _, absolute := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s absolute=%v", tt.name, absolute), func(t *testing.T) {
				dir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(dir, "real", "sub"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(dir, "real", "sub"), filepath.Join(dir, "link")); err != nil {
					t.Fatal(err)
				}
				named := dir + string(filepath.Separator) + tt.named
				if err := os.WriteFile(named, []byte("named\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, tt.decoy), []byte("decoy\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				artifact := tt.named
				if absolute {
					artifact = named
				}

				recorder := &mockAuditLogger{}
				ctx := model.NewRootContext(&model.RootContextOptions{
					Params:       map[string]string{"artifact": artifact},
					WorkflowFile: "test.yaml",
					WorkingDir:   dir,
				})
				ctx.AuditLogger = recorder
				var offered string
				ctx.UIStepHandler = func(req *model.UIStepRequest) (model.UIStepResult, error) {
					text, err := os.ReadFile(req.Document)
					if err != nil {
						t.Fatal(err)
					}
					offered = string(text)
					return model.UIStepResult{Outcome: model.UIApproveOutcome}, nil
				}
				step := documentApprovalStep()
				if outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{}); err != nil || outcome != OutcomeSuccess {
					t.Fatalf("ExecuteUIStep() = %s, %v; want success", outcome, err)
				}

				if offered != "named\n" {
					t.Errorf("the approval offered %q, want the named file's text %q", offered, "named\n")
				}
				want := sha256.Sum256([]byte("named\n"))
				if end := findAuditEvent(recorder.events, audit.EventStepEnd); end == nil || end.Data["document_sha256"] != hex.EncodeToString(want[:]) {
					t.Errorf("step_end should record the named file's hash %x, got %+v", want, recorder.events)
				}
			})
		}
	}
}

func TestExecuteUIStepRecordsTheRevisionTheUIVerified(t *testing.T) {
	doc := filepath.Join(t.TempDir(), "brief.md")
	if err := os.WriteFile(doc, []byte("reviewed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reviewed := sha256.Sum256([]byte("reviewed\n"))
	recorder := &mockAuditLogger{}
	ctx := model.NewRootContext(&model.RootContextOptions{Params: map[string]string{"artifact": doc}, WorkflowFile: "test.yaml"})
	ctx.AuditLogger = recorder
	ctx.UIStepHandler = func(*model.UIStepRequest) (model.UIStepResult, error) {
		// The file changes after the UI checked it against the preview; the
		// audit keeps the revision the user reviewed.
		if err := os.WriteFile(doc, []byte("written after the check\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return model.UIStepResult{Outcome: model.UIApproveOutcome, DocumentSHA256: hex.EncodeToString(reviewed[:])}, nil
	}

	step := documentApprovalStep()
	if outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{}); err != nil || outcome != OutcomeSuccess {
		t.Fatalf("ExecuteUIStep() = %s, %v; want success", outcome, err)
	}
	end := findAuditEvent(recorder.events, audit.EventStepEnd)
	if end == nil || end.Data["document_sha256"] != hex.EncodeToString(reviewed[:]) {
		t.Fatalf("step_end should record the reviewed revision %x, got %+v", reviewed, recorder.events)
	}
}

func TestExecuteUIStepKeepsDecisionsOtherThanApproveWhenDocumentDisappears(t *testing.T) {
	tests := []struct {
		name        string
		result      model.UIStepResult
		wantOutcome StepOutcome
		wantStatus  string
		wantUI      any
	}{
		{"reject", model.UIStepResult{Outcome: "reject"}, OutcomeSuccess, "success", "reject"},
		{"cancel", model.UIStepResult{Canceled: true}, OutcomeAborted, string(OutcomeAborted), nil},
		{"approve", model.UIStepResult{Outcome: model.UIApproveOutcome}, OutcomeFailed, "failed", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := filepath.Join(t.TempDir(), "brief.md")
			if err := os.WriteFile(doc, []byte("draft\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			recorder := &mockAuditLogger{}
			ctx := model.NewRootContext(&model.RootContextOptions{Params: map[string]string{"artifact": doc}, WorkflowFile: "test.yaml"})
			ctx.AuditLogger = recorder
			ctx.UIStepHandler = func(*model.UIStepRequest) (model.UIStepResult, error) {
				if err := os.Remove(doc); err != nil {
					t.Fatal(err)
				}
				return tt.result, nil
			}

			step := documentApprovalStep()
			outcome, err := ExecuteUIStep(&step, ctx, &mockLogger{})
			if outcome != tt.wantOutcome || (err != nil) != (tt.wantOutcome == OutcomeFailed) {
				t.Fatalf("ExecuteUIStep() = %s, %v; want %s", outcome, err, tt.wantOutcome)
			}
			end := findAuditEvent(recorder.events, audit.EventStepEnd)
			if end == nil {
				t.Fatalf("no step_end in %+v", recorder.events)
			}
			if end.Data["outcome"] != tt.wantStatus || end.Data["ui_outcome"] != tt.wantUI {
				t.Fatalf("step_end outcome = %v, ui_outcome = %v; want %s, %v", end.Data["outcome"], end.Data["ui_outcome"], tt.wantStatus, tt.wantUI)
			}
			if tt.wantOutcome != OutcomeFailed && (end.Data["document"] != doc || end.Data["document_sha256"] != nil) {
				t.Fatalf("step_end should name the document without a hash, got %+v", end.Data)
			}
		})
	}
}

func TestDocumentEvidenceStreamsTheHash(t *testing.T) {
	doc := filepath.Join(t.TempDir(), "large.md")
	content := []byte(strings.Repeat("0123456789abcdef", 1<<20)) // 16 MiB
	if err := os.WriteFile(doc, content, 0o600); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(content)

	// Not parallel: other tests must not allocate while this one measures.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got, err := documentEvidence(doc, model.UIStepResult{Outcome: model.UIApproveOutcome})
	runtime.ReadMemStats(&after)

	if err != nil || got["document_sha256"] != hex.EncodeToString(want[:]) {
		t.Fatalf("documentEvidence() = %v, %v; want hash %x", got, err, want)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Fatalf("hashing a 16 MiB document allocated %d bytes; want it streamed", allocated)
	}
}
