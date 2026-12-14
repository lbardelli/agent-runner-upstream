package uistep

import (
	"regexp"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/google/go-cmp/cmp"
	"github.com/muesli/termenv"

	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/tuistyle"
)

func TestUIModelRendersInputsAndActionsTogether(t *testing.T) {
	m := newModel(adapterRequest())

	view := tuistyle.Sanitize(m.View())

	for _, want := range []string{"CLI adapter", "claude", "codex"} {
		if !strings.Contains(view, want) {
			t.Fatalf("View() missing %q:\n%s", want, view)
		}
	}
	if !strings.Contains(view, "[ Continue ]") {
		t.Fatalf("single-input form should render its Continue button:\n%s", view)
	}
	if strings.Contains(view, "Option") || strings.Contains(view, "Select") {
		t.Fatalf("View() should not render keyboard hints inline:\n%s", view)
	}
}

func TestUIModelHighlightsFocusedOptionAndButton(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	for _, dark := range []bool{true, false} {
		lipgloss.SetHasDarkBackground(dark)
		m := newModel(cancelableAdapterRequest())

		view := m.View()
		if line := lineContaining(t, view, "claude"); !hasBackground(line) {
			t.Fatalf("dark=%v: focused option should carry a background highlight, got %q", dark, line)
		}
		if line := lineContaining(t, view, "codex"); hasBackground(line) {
			t.Fatalf("dark=%v: unfocused option should not carry a background, got %q", dark, line)
		}
		if seg := segmentContaining(t, view, "Continue"); hasBackground(seg) {
			t.Fatalf("dark=%v: unfocused button should not carry a background, got %q", dark, seg)
		}

		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
		view = next.(*uiModel).View()
		if seg := segmentContaining(t, view, "Continue"); !hasBackground(seg) {
			t.Fatalf("dark=%v: focused button should carry a background highlight, got %q", dark, seg)
		}
		if seg := segmentContaining(t, view, "Cancel"); hasBackground(seg) {
			t.Fatalf("dark=%v: unfocused button should not carry a background, got %q", dark, seg)
		}
		if line := lineContaining(t, view, "claude"); hasBackground(line) {
			t.Fatalf("dark=%v: option should lose its highlight when focus leaves the input, got %q", dark, line)
		}
	}
}

func TestUIModelSingleInputFormTabFocusesContinue(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	m := newModel(adapterRequest())
	if got := strings.Join(m.HelpParts(), " "); !strings.Contains(got, "tab focus") {
		t.Fatalf("single-input form should offer tab focus, got %q", got)
	}

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(*uiModel)
	if seg := segmentContaining(t, m.View(), "Continue"); !hasBackground(seg) {
		t.Fatalf("tab should focus the Continue button, got %q", seg)
	}

	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(*uiModel)
	if cmd == nil || m.Result().Outcome != "continue" || m.Result().Inputs["cli"] != "claude" {
		t.Fatalf("enter on Continue should submit continue with claude, got %+v", m.Result())
	}
}

// hasBackground reports whether s contains an SGR sequence that sets a
// background color.
func hasBackground(s string) bool {
	return backgroundSGR.MatchString(s)
}

var backgroundSGR = regexp.MustCompile(`\x1b\[(?:\d+;)*48;`)

// lineContaining returns the rendered line showing text, failing the test
// when text is not on screen.
func lineContaining(t *testing.T, view, text string) string {
	t.Helper()
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(tuistyle.Sanitize(line), text) {
			return line
		}
	}
	t.Fatalf("%q is not rendered:\n%s", text, tuistyle.Sanitize(view))
	return ""
}

// segmentContaining returns the styled run that renders text: from the last
// SGR sequence before it through the end of text.
func segmentContaining(t *testing.T, view, text string) string {
	t.Helper()
	line := lineContaining(t, view, text)
	idx := strings.Index(line, text)
	if idx < 0 {
		t.Fatalf("%q is split by styling in line %q", text, line)
	}
	start := strings.LastIndex(line[:idx], "\x1b[")
	if start < 0 {
		start = 0
	}
	return line[start : idx+len(text)]
}

func TestNewHandlerNilRequestReturnsError(t *testing.T) {
	handler := NewHandler(nil, nil)

	_, err := handler(nil)
	if err == nil || !strings.Contains(err.Error(), "ui step request is nil") {
		t.Fatalf("expected nil request error, got %v", err)
	}
}

func TestUIModelArrowKeysKeepInputFocusedAndTabFocusesAction(t *testing.T) {
	m := newModel(cancelableAdapterRequest())

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(*uiModel)
	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "▶ codex") {
		t.Fatalf("input highlight should remain on codex after arrow down, got:\n%s", view)
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(*uiModel)
	view = tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "[ Continue ]") {
		t.Fatalf("focused action should render as a button, got:\n%s", view)
	}
}

func TestUIModelWrapsButtonRowBetweenButtons(t *testing.T) {
	m := newModel(cancelableAdapterRequest())
	m.SetWidth(20)

	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "[ Continue ]\n[ Cancel ]") {
		t.Fatalf("a row wider than the form should wrap between buttons, got:\n%s", view)
	}

	m.SetWidth(80)
	view = tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "[ Continue ]  [ Cancel ]") {
		t.Fatalf("a row that fits should stay on one line, got:\n%s", view)
	}
}

func TestUIModelKeepsEachButtonLabelOnOneLine(t *testing.T) {
	m := newModel(&model.UIStepRequest{
		StepID: "save",
		Title:  "Save",
		Actions: []model.UIAction{
			{Label: "Continue", Outcome: "continue"},
			{Label: "Save\nand   exit", Outcome: "save"},
			{Label: "A:  Save   now", Outcome: "save_now"},
			{Label: "A label much wider than twenty columns", Outcome: "long"},
		},
	})

	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "[ Continue ]  [ Save and   exit ]  [ A:  Save   now ]") {
		t.Fatalf("labels should render as authored, with line breaks as spaces, got:\n%s", view)
	}

	m.SetWidth(20)
	view = tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "\n[ A label much wider than twenty columns ]\n") {
		t.Fatalf("a button wider than the form should take a row of its own, got:\n%s", view)
	}
}

func TestUIModelLeftRightMoveFocusedInputSelection(t *testing.T) {
	m := newModel(cancelableAdapterRequest())

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = next.(*uiModel)
	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "▶ codex") {
		t.Fatalf("input highlight should move to codex after right, got:\n%s", view)
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	m = next.(*uiModel)
	view = tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "▶ claude") {
		t.Fatalf("input highlight should move to claude after left, got:\n%s", view)
	}
}

func TestUIModelHelpPartsReflectFocus(t *testing.T) {
	m := newModel(cancelableAdapterRequest())
	if got := strings.Join(m.HelpParts(), " "); !strings.Contains(got, "↑↓ option") || strings.Contains(got, "←→ action") {
		t.Fatalf("input help should show option controls only, got %q", got)
	}

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(*uiModel)
	if got := strings.Join(m.HelpParts(), " "); strings.Contains(got, "↑↓ option") || !strings.Contains(got, "←→ action") {
		t.Fatalf("action help should show action controls and omit option controls, got %q", got)
	}
}

func TestUIModelActionsRenderHorizontallyAndLeftRightMovesFocus(t *testing.T) {
	m := newModel(&model.UIStepRequest{
		StepID: "welcome",
		Title:  "Welcome",
		Actions: []model.UIAction{
			{Label: "Continue", Outcome: "continue"},
			{Label: "Not now", Outcome: "not_now"},
			{Label: "Dismiss", Outcome: "dismiss"},
		},
	})

	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "[ Continue ]  [ Not now ]  [ Dismiss ]") {
		t.Fatalf("actions should render on one row, got:\n%s", view)
	}

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = next.(*uiModel)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(*uiModel)
	if cmd == nil {
		t.Fatal("expected enter on focused action to quit")
	}
	if m.result.Outcome != "not_now" {
		t.Fatalf("outcome = %q, want not_now", m.result.Outcome)
	}
}

func TestUIModelBodyWrapsSoftLineBreaksAsParagraphs(t *testing.T) {
	m := newModel(&model.UIStepRequest{
		StepID: "explain-tutor",
		Title:  "Tutorial Step",
		Body: "The next step opens a separate tutorial agent session. It will review the\n" +
			"plan, answer questions in context, and preview how the headless implementor\n" +
			"will execute the task.",
		Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
	})
	m.SetWidth(76)

	view := tuistyle.Sanitize(m.View())
	lines := strings.Split(view, "\n")
	for _, line := range lines {
		if line == "review the" || line == "implementor" {
			t.Fatalf("body should not orphan YAML source-line tails as standalone wrapped lines:\n%s", view)
		}
		if strings.HasSuffix(line, "   ") {
			t.Fatalf("body lines should not be padded by a width box:\n%q\n\n%s", line, view)
		}
	}
	if !strings.Contains(view, "implementor will") {
		t.Fatalf("soft line break should keep adjacent words together when wrapping, got:\n%s", view)
	}
}

func TestUIModelBodyPreservesIndentedHardLines(t *testing.T) {
	m := newModel(&model.UIStepRequest{
		StepID: "intro-ui",
		Title:  "Live Workflow Demo",
		Body: "Try navigating now:\n" +
			"  ↑/↓  move between steps\n" +
			"  d    drill into a sub-workflow\n" +
			"  j/k  scroll this pane",
		Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
	})
	m.SetWidth(90)

	view := tuistyle.Sanitize(m.View())
	for _, want := range []string{
		"Try navigating now:",
		"  ↑/↓  move between steps",
		"  d    drill into a sub-workflow",
		"  j/k  scroll this pane",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("body should preserve indented hard line %q, got:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Try navigating now: ↑/↓") {
		t.Fatalf("body should not flatten indented help text into prose, got:\n%s", view)
	}
}

func TestUIModelEnterOnFocusedActionFiresOutcomeWithHighlightedInput(t *testing.T) {
	m := newModel(adapterRequest())
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyTab})

	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(*uiModel)
	if cmd == nil {
		t.Fatal("expected enter on action to quit")
	}
	if m.result.Outcome != "continue" {
		t.Fatalf("outcome = %q, want continue", m.result.Outcome)
	}
	if got := m.result.Inputs["cli"]; got != "codex" {
		t.Fatalf("input cli = %q, want codex", got)
	}
}

func TestUIModelEnterOnSimplePickerSubmitsImmediately(t *testing.T) {
	m := newModel(adapterRequest())

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(*uiModel)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(*uiModel)

	if cmd == nil {
		t.Fatal("expected enter on simple picker to submit")
	}
	if !m.done {
		t.Fatal("expected simple picker to be done")
	}
	if m.result.Outcome != "continue" {
		t.Fatalf("outcome = %q, want continue", m.result.Outcome)
	}
	if got := m.result.Inputs["cli"]; got != "codex" {
		t.Fatalf("input cli = %q, want codex", got)
	}
}

// The live-run view embeds the form's styled output as is, so the form is
// the only place escape sequences and control characters in workflow text
// are removed.
func TestUIModelStripsControlSequencesFromRequestText(t *testing.T) {
	// With no color profile, the form emits no styling of its own, so any
	// escape sequence in the output came from the request.
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.Ascii)
	t.Cleanup(func() { lipgloss.SetColorProfile(previous) })

	const injected = "\x1b[31m\x1b[2J\x1b]0;pwned\x07\u009b1m\a\r"
	m := newModel(&model.UIStepRequest{
		StepID:   "pick-cli",
		Title:    "Title" + injected,
		Body:     "Body" + injected,
		Document: "/docs/brief.md" + injected,
		Inputs: []model.UIInput{{
			Kind:    "single_select",
			ID:      "cli",
			Prompt:  "Prompt" + injected,
			Options: []string{"First" + injected, "Second" + injected},
		}},
		Actions: []model.UIAction{
			{Label: "Go" + injected, Outcome: "continue"},
			{Label: "Stop" + injected, Outcome: "cancel"},
		},
	})

	for name, view := range map[string]string{"option focused": m.View(), "action focused": focusAction(m)} {
		for _, want := range []string{"Title", "Body", "brief.md", "Prompt", "First", "Second", "Go", "Stop"} {
			if !strings.Contains(view, want) {
				t.Fatalf("%s: form lost %q:\n%q", name, want, view)
			}
		}
		for _, r := range view {
			if r != '\n' && (r < 0x20 || (r >= 0x7f && r <= 0x9f)) {
				t.Fatalf("%s: form passed control character %U through from the request:\n%q", name, r, view)
			}
		}
	}
}

func TestUIModelShowsTheDocumentAwaitingApproval(t *testing.T) {
	m := newModel(approvalRequest())

	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "Document: /work/docs/brief.md") {
		t.Fatalf("approval form should name its document:\n%s", view)
	}
	if strings.Index(view, "Document:") > strings.Index(view, "[ Approve ]") {
		t.Fatalf("document should be named above the buttons:\n%s", view)
	}
}

func TestUIModelApproveResolvesWithApproveOutcomeFromAnyFocus(t *testing.T) {
	req := approvalRequest()
	req.Inputs = []model.UIInput{{Kind: "single_select", ID: "scope", Prompt: "Scope", Options: []string{"project", "global"}}}
	m := newModel(req)
	m.Update(tea.KeyMsg{Type: tea.KeyDown})  // scope: global
	m.Update(tea.KeyMsg{Type: tea.KeyTab})   // Approve
	m.Update(tea.KeyMsg{Type: tea.KeyRight}) // Reject
	if idx, ok := m.EnterAction(); !ok || idx != 1 {
		t.Fatalf("setup: Enter fires action %d (%v), want Reject", idx, ok)
	}

	if !m.Approve() {
		t.Fatal("Approve() = false on a document approval")
	}
	if !m.Done() {
		t.Fatal("Approve() should resolve the form")
	}
	want := model.UIStepResult{Outcome: model.UIApproveOutcome, Inputs: map[string]string{"scope": "global"}}
	if diff := cmp.Diff(want, m.Result()); diff != "" {
		t.Fatalf("Result() mismatch (-want +got):\n%s", diff)
	}
}

func TestUIModelApproveIgnoresFormsWithoutDocument(t *testing.T) {
	req := approvalRequest()
	req.Document = ""
	m := newModel(req)

	if m.IsDocumentApproval() {
		t.Fatal("a form without a document is not a document approval")
	}
	if m.Approve() || m.Done() {
		t.Fatal("Approve() must not resolve a form without a document")
	}
}

func approvalRequest() *model.UIStepRequest {
	return &model.UIStepRequest{
		StepID:   "approve-brief",
		Title:    "Approve the brief",
		Body:     "Read the brief, then decide.",
		Document: "/work/docs/brief.md",
		Actions: []model.UIAction{
			{Label: "Approve", Outcome: model.UIApproveOutcome},
			{Label: "Reject", Outcome: "reject"},
		},
	}
}

func focusAction(m *uiModel) string {
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	return next.(*uiModel).View()
}

func adapterRequest() *model.UIStepRequest {
	return &model.UIStepRequest{
		StepID: "pick-cli",
		Title:  "Pick CLI",
		Body:   "Choose the CLI adapter.",
		Inputs: []model.UIInput{{
			Kind:    "single_select",
			ID:      "cli",
			Prompt:  "CLI adapter",
			Options: []string{"claude", "codex"},
		}},
		Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
	}
}

func cancelableAdapterRequest() *model.UIStepRequest {
	req := adapterRequest()
	req.Actions = []model.UIAction{
		{Label: "Continue", Outcome: "continue"},
		{Label: "Cancel", Outcome: "cancel"},
	}
	return req
}
