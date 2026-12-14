package runview

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/google/go-cmp/cmp"
	"github.com/muesli/termenv"

	iexec "github.com/codagent/agent-runner/internal/exec"
	"github.com/codagent/agent-runner/internal/liverun"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/tuistyle"
)

// forwardingLiveProgram exercises the same Coordinator-to-Bubble-Tea message
// boundary as a live run while keeping the integration fixture deterministic.
type forwardingLiveProgram struct {
	model     *Model
	sent      chan tea.Msg
	firstSent time.Time
}

func (p *forwardingLiveProgram) ReleaseTerminal() error { return nil }
func (p *forwardingLiveProgram) RestoreTerminal() error { return nil }
func (p *forwardingLiveProgram) Send(msg tea.Msg) {
	if p.firstSent.IsZero() {
		p.firstSent = time.Now()
	}
	updated, _ := p.model.Update(msg)
	p.model = updated.(*Model)
	if p.sent != nil {
		p.sent <- msg
	}
}

func TestINT002LiveCoordinatorPreservesOutputAndUIOwnership(t *testing.T) {
	sessionDir := t.TempDir()
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	parent := &StepNode{ID: "parent", Type: NodeHeadlessAgent, Status: StatusInProgress, Parent: root}
	work := &StepNode{ID: "work", Type: NodeShell, Status: StatusInProgress, Parent: parent}
	call := &StepNode{ID: "call", Type: NodeAgentCall, Status: StatusInProgress, Parent: parent, CallID: "call-1"}
	ui := &StepNode{ID: "choose", Type: NodeUI, Status: StatusInProgress, Parent: parent}
	parent.Children = []*StepNode{work, call, ui}
	root.Children = []*StepNode{parent}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.sessionDir = sessionDir
	m.running = true
	m.altScreen = true
	m.followActive = true
	m.followTail = true

	program := &forwardingLiveProgram{model: m, sent: make(chan tea.Msg, 32)}
	coordinator := liverun.NewCoordinator(program, sessionDir)
	runner := coordinator.TUIProcessRunner(nil)
	prefixes, ok := runner.(liverun.PrefixSetter)
	if !ok {
		t.Fatal("live process runner must expose prefix ownership")
	}

	prefix := "[parent, work]"
	prefixes.SetPrefix(prefix)
	started := time.Now()
	if _, err := runner.RunShell("printf '\\033[31mfirst'; sleep 0.02; printf ' second'; printf 'warning' >&2", true, ""); err != nil {
		t.Fatalf("deterministic shell fixture: %v", err)
	}
	if latency := program.firstSent.Sub(started); latency > 100*time.Millisecond {
		t.Fatalf("first-byte fixture exceeded 100ms target: %s", latency)
	}
	m = program.model
	if strings.Contains(m.selectedNode().Stdout, "\x1b") || !strings.Contains(m.selectedNode().Stdout, "first second") {
		t.Fatalf("display output was not sanitized: %q", m.selectedNode().Stdout)
	}
	raw, err := os.ReadFile(filepath.Join(sessionDir, "output", liverun.SanitizeOutputPrefix(prefix)+".out"))
	if err != nil || !strings.Contains(string(raw), "\x1b[31mfirst") {
		t.Fatalf("raw output was not persisted at escaped path: %q, %v", raw, err)
	}

	callPrefix := "[parent, call:call-1]"
	if _, err := runner.RunAgent(&iexec.AgentProcessOptions{
		Context: context.Background(), Args: []string{"sh", "-c", "printf 'call output'"}, CaptureStdout: true, Prefix: callPrefix,
	}); err != nil {
		t.Fatalf("deterministic call fixture: %v", err)
	}
	if call.Stdout != "call output" || parent.Stdout != "" {
		t.Fatalf("parent/call output ownership leaked: parent=%q call=%q", parent.Stdout, call.Stdout)
	}

	result := make(chan model.UIStepResult, 1)
	go func() {
		got, err := coordinator.HandleUIStep(&model.UIStepRequest{StepID: "choose", Title: "Choose", Body: strings.Repeat("scroll ", 80), Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}}})
		if err != nil {
			t.Errorf("HandleUIStep: %v", err)
		}
		result <- got
	}()
	deadline := time.After(time.Second)
	for {
		select {
		case msg := <-program.sent:
			if _, ok := msg.(*liverun.UIRequestMsg); ok {
				goto uiForwarded
			}
		case <-deadline:
			t.Fatal("coordinator did not forward UI request")
		}
	}

uiForwarded:
	m = program.model
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = updated.(*Model)
	if m.liveUI == nil || m.selectedNode() == ui {
		t.Fatal("tree navigation should leave the UI request pending")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)
	if m.liveUI != nil {
		t.Fatal("selected form action should resolve the embedded UI")
	}
	select {
	case got := <-result:
		if got.Outcome != "continue" {
			t.Fatalf("UI outcome = %q", got.Outcome)
		}
	case <-time.After(time.Second):
		t.Fatal("resolved UI did not release coordinator")
	}

	if err := coordinator.NotifyDone("success", nil); err != nil {
		t.Fatalf("NotifyDone success: %v", err)
	}
	if program.model.showSummary {
		t.Fatal("successful coordinator completion should retain the detailed view")
	}

	failedRoot := &StepNode{ID: "failed-workflow", Type: NodeRoot, Status: StatusInProgress}
	nested := &StepNode{ID: "nested", Type: NodeSubWorkflow, Status: StatusFailed, Parent: failedRoot}
	failedLeaf := &StepNode{ID: "failed-leaf", Type: NodeShell, Status: StatusFailed, Parent: nested}
	nested.Children = []*StepNode{failedLeaf}
	failedRoot.Children = []*StepNode{nested}
	failedModel := newTestModel(&Tree{Root: failedRoot}, FromLiveRun)
	failedModel.running = true
	failedProgram := &forwardingLiveProgram{model: failedModel}
	if err := liverun.NewCoordinator(failedProgram, t.TempDir()).NotifyDone("failed", nil); err != nil {
		t.Fatalf("NotifyDone failure: %v", err)
	}
	if got := failedProgram.model.selectedNode(); got != failedLeaf || len(failedProgram.model.path) != 1 {
		t.Fatalf("failed completion should select nested failed leaf at root: selected=%v path=%d", got, len(failedProgram.model.path))
	}
}

func TestLiveUIRequestRendersInsideRunViewChromeAndReturnsAction(t *testing.T) {
	root := &StepNode{ID: "onboarding-welcome", Type: NodeRoot, Status: StatusInProgress}
	ui := &StepNode{ID: "welcome", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{ui}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.followActive = true
	m.followTail = true

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID: "welcome",
			Title:  "Welcome to Agent Runner",
			Body:   "Choose how to start.",
			Actions: []model.UIAction{
				{Label: "Continue", Outcome: "continue"},
				{Label: "Not now", Outcome: "not_now"},
				{Label: "Dismiss", Outcome: "dismiss"},
			},
		},
		Reply: reply,
	})
	m = updated.(*Model)

	view := tuistyle.Sanitize(m.View())
	for _, want := range []string{"Agent Runner", "onboarding-welcome", "welcome", "Current form", "Welcome to Agent Runner"} {
		if !strings.Contains(view, want) {
			t.Fatalf("run view missing %q while rendering live UI:\n%s", want, view)
		}
	}
	if !strings.Contains(view, "[ Continue ]  [ Not now ]  [ Dismiss ]") {
		t.Fatalf("actions should render inside the detail pane on one row:\n%s", view)
	}
	if !strings.Contains(view, "↑↓ step") {
		t.Fatalf("run view should show step navigation while live UI is visible:\n%s", view)
	}
	if !strings.Contains(view, "q quit") {
		t.Fatalf("run view should keep quit shortcut visible while live UI has focus:\n%s", view)
	}
	if !strings.Contains(view, "←→ action") || !strings.Contains(view, "enter select") {
		t.Fatalf("run view should show live UI shortcuts in the footer:\n%s", view)
	}
	if strings.Contains(view, "esc cancel") {
		t.Fatalf("live run view should not advertise esc cancel:\n%s", view)
	}
	if !strings.Contains(view, "esc quit") {
		t.Fatalf("top-level live run view should advertise esc quit:\n%s", view)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)

	select {
	case got := <-reply:
		if got.Outcome != "not_now" {
			t.Fatalf("outcome = %q, want not_now", got.Outcome)
		}
	default:
		t.Fatal("expected live UI result to be sent")
	}
	if m.liveUI != nil {
		t.Fatal("live UI state should clear after action")
	}
}

func TestLiveUIRequestAutoFollowsInProgressTopLevelStep(t *testing.T) {
	root := &StepNode{ID: "onboarding-welcome", Type: NodeRoot, Status: StatusInProgress}
	welcome := &StepNode{ID: "welcome", Type: NodeUI, Status: StatusSuccess, Parent: root}
	dismissed := &StepNode{ID: "set-dismissed", Type: NodeShell, Status: StatusSkipped, Parent: root}
	setup := &StepNode{ID: "setup", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: root}
	completed := &StepNode{ID: "set-completed", Type: NodeShell, Status: StatusPending, Parent: root}
	pickScope := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: setup}
	setup.Children = []*StepNode{pickScope}
	root.Children = []*StepNode{welcome, dismissed, setup, completed}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true
	m.followActive = true
	m.followTail = true
	m.cursor = 0

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "pick-scope",
			Title:   "Config Scope",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})
	m = updated.(*Model)

	if !m.followActive || !m.followTail {
		t.Fatal("live UI request should preserve engaged auto-follow")
	}
	if got := m.selectedNode(); got != pickScope {
		t.Fatalf("selected node = %v, want active UI leaf", got)
	}
}

func TestLiveUIRequestPreservesPausedSelectionUntilJumpToLive(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	setup := &StepNode{ID: "setup", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: root, SubLoaded: true}
	intro := &StepNode{ID: "intro", Type: NodeShell, Status: StatusInProgress, Parent: setup}
	pick := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: setup}
	setup.Children = []*StepNode{intro, pick}
	root.Children = []*StepNode{setup}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true
	m.path = []*StepNode{root, setup}
	m.setSelected(intro)
	m.followActive = false
	m.followTail = false

	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "pick-scope",
			Title:   "Pick Scope",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)

	if got := m.selectedNode(); got != intro {
		t.Fatalf("pending UI stole paused selection: got %v, want %v", got, intro)
	}
	if m.followActive || m.followTail {
		t.Fatalf("pending UI re-engaged paused follow: active=%v tail=%v", m.followActive, m.followTail)
	}
	if len(m.path) != 2 || m.path[1] != setup {
		t.Fatalf("pending UI changed manual scope: %#v", m.path)
	}
}

func TestLiveUIRequestWithoutAuditCanOnlySubmitOnItsStep(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	other := &StepNode{ID: "prepare", Type: NodeShell, Status: StatusPending, Parent: root}
	pick := &StepNode{ID: "confirm", Type: NodeUI, Status: StatusPending, Parent: root}
	root.Children = []*StepNode{other, pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.sessionDir = t.TempDir()
	m.altScreen = true
	m.running = true
	m.setSelected(other)

	// Production sends no step-state message for a UI step, so the request
	// alone must locate the form's step.
	reply := make(chan model.UIStepResult, 1)
	m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:     pick.ID,
			StepPrefix: "[confirm]",
			Title:      "Confirm",
			Actions:    []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})

	if view := tuistyle.Sanitize(m.View()); strings.Contains(view, "[ Continue ]") {
		t.Fatalf("paused selection should show the other step, got:\n%s", view)
	}
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	m.Update(enter)
	select {
	case got := <-reply:
		t.Fatalf("enter submitted an unrendered form: %+v", got)
	default:
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "[ Continue ]") {
		t.Fatalf("jumping to the active step should show Continue, got:\n%s", view)
	}
	summary := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}}
	m.Update(summary)
	if view := tuistyle.Sanitize(m.View()); strings.Contains(view, "[ Continue ]") {
		t.Fatalf("summary should cover the form, got:\n%s", view)
	}
	m.Update(enter)
	select {
	case got := <-reply:
		t.Fatalf("enter submitted a form covered by the summary: %+v", got)
	default:
	}
	m.Update(summary)
	m.Update(enter)
	select {
	case got := <-reply:
		if got.Outcome != "continue" {
			t.Fatalf("outcome = %q, want continue", got.Outcome)
		}
	default:
		t.Fatal("enter should submit once Continue is visible")
	}
}

func TestLiveUIFollowSurvivesRefreshWithStaleActiveStepPrefix(t *testing.T) {
	root := &StepNode{ID: "onboarding", Type: NodeRoot, Status: StatusInProgress}
	autonomousDemo := &StepNode{ID: "autonomous-demo", Type: NodeHeadlessAgent, Status: StatusSuccess, Parent: root}
	reviewAutonomous := &StepNode{ID: "review-autonomous", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{autonomousDemo, reviewAutonomous}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true
	m.followActive = false
	m.cursor = 0
	m.activeStepPrefix = "[autonomous-demo]"

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "review-autonomous",
			Title:   "Review Autonomous",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})
	m = updated.(*Model)
	m.followActive = false
	m.cursor = 0

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	if got := m.selectedNode(); got != reviewAutonomous {
		t.Fatalf("after l selected node = %v, want review-autonomous", got)
	}

	m.Update(tuistyle.RefreshMsg{})

	if got := m.selectedNode(); got != reviewAutonomous {
		t.Fatalf("after refresh selected node = %v, want review-autonomous", got)
	}
}

func TestLiveUIRequestPreservesManualDrillForSiblingSubWorkflow(t *testing.T) {
	root := &StepNode{ID: "onboarding", Type: NodeRoot, Status: StatusInProgress}
	guided := &StepNode{ID: "guided-workflow", Type: NodeSubWorkflow, Status: StatusSuccess, Parent: root, SubLoaded: true}
	final := &StepNode{ID: "summary", Type: NodeUI, Status: StatusSuccess, Parent: guided}
	guided.Children = []*StepNode{final}
	validator := &StepNode{ID: "validator", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: root, SubLoaded: true}
	intro := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: validator}
	validator.Children = []*StepNode{intro}
	root.Children = []*StepNode{guided, validator}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true
	m.path = []*StepNode{root, guided}
	m.cursor = 0
	m.followActive = false

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "intro-ui",
			Title:   "Agent Validator",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})
	m = updated.(*Model)

	if m.followActive {
		t.Fatal("pending UI should not re-enable paused active follow")
	}
	if len(m.path) != 2 || m.path[1] != guided {
		t.Fatalf("auto-follow should preserve manual scope, got %d segments", len(m.path))
	}
	if got := m.selectedNode(); got != final {
		t.Fatalf("selected node = %v, want scoped selection", got)
	}
	if m.liveUIVisible() {
		t.Fatal("out-of-scope live UI should not replace scoped detail")
	}
}

func TestLiveUIRequestUsesRunViewSpecificInputHelp(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.followActive = true
	m.followTail = true

	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID: "pick-scope",
			Title:  "Pick Scope",
			Inputs: []model.UIInput{{
				Kind:    "single_select",
				ID:      "scope",
				Prompt:  "Scope",
				Options: []string{"local", "global"},
			}},
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)

	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "↑↓ step") || !strings.Contains(view, "j/k scroll") {
		t.Fatalf("live UI help should show run-view step and scroll navigation:\n%s", view)
	}
	if !strings.Contains(view, "←→ option") {
		t.Fatalf("live UI help should show left/right option navigation:\n%s", view)
	}
	if strings.Contains(view, "↑↓ option") || strings.Contains(view, "pgup") || strings.Contains(view, "pgdn") {
		t.Fatalf("live UI help should not claim arrows move options or page keys scroll in run view:\n%s", view)
	}
}

func TestLiveUIRequestLeavesInapplicableKeysWithRunViewChrome(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true

	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "pick-scope",
			Title:   "Pick Scope",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("?")})
	m = updated.(*Model)
	if !m.showLegend {
		t.Fatal("inapplicable form key should remain available to run-view chrome")
	}
	if m.liveUI == nil {
		t.Fatal("inapplicable form key should not resolve the pending UI step")
	}
}

func TestLiveUIRequestJKKeysScrollText(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.termHeight = 12

	body := strings.Join([]string{
		"line 01",
		"line 02",
		"line 03",
		"line 04",
		"line 05",
		"line 06",
		"line 07",
		"line 08",
		"line 09",
		"line 10",
	}, "\n")
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "intro-ui",
			Title:   "Intro",
			Body:    body,
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)

	before := m.detailOffset
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	m = updated.(*Model)
	if m.detailOffset <= before {
		t.Fatalf("j should increase live UI scroll offset: before=%d after=%d", before, m.detailOffset)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})
	m = updated.(*Model)
	if m.detailOffset != 0 {
		t.Fatalf("k should scroll live UI back to top, got offset %d", m.detailOffset)
	}
}

func TestLiveUIRequestManualScrollSurvivesRefresh(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true
	m.termHeight = 12

	body := strings.Join([]string{
		"line 01",
		"line 02",
		"line 03",
		"line 04",
		"line 05",
		"line 06",
		"line 07",
		"line 08",
		"line 09",
		"line 10",
	}, "\n")
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "intro-ui",
			Title:   "Intro",
			Body:    body,
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	m = updated.(*Model)
	scrolled := m.detailOffset
	if scrolled == 0 {
		t.Fatal("j should scroll the live UI before refresh")
	}

	m.handleRefreshMsg()

	if m.detailOffset != scrolled {
		t.Fatalf("refresh should preserve manual live UI scroll: before=%d after=%d", scrolled, m.detailOffset)
	}
}

func TestLiveUIRequestQUsesRunViewQuitConfirmation(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true

	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "intro-ui",
			Title:   "Intro",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)

	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "q quit") {
		t.Fatalf("live UI help should show q quit:\n%s", view)
	}

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	m = updated.(*Model)
	if cmd != nil {
		t.Fatal("q should show quit confirmation before quitting")
	}
	if !m.quitConfirming {
		t.Fatal("q should enter quit confirmation while live UI is active")
	}

	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if cmd == nil {
		t.Fatal("y should confirm quit while live UI is active")
	}
}

func TestLiveUIRequestXUsesRunViewCancelConfirmation(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true

	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "intro-ui",
			Title:   "Intro",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)

	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "x cancel run") {
		t.Fatalf("live UI help should show x cancel run:\n%s", view)
	}

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	m = updated.(*Model)
	if cmd != nil || !strings.Contains(m.View(), "Cancel the run?") {
		t.Fatal("x should show the cancel confirmation while live UI is active")
	}

	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	m = updated.(*Model)
	if cmd == nil || !m.CancelRequested() {
		t.Fatal("y should confirm cancel while live UI is active")
	}
}

func TestLiveUIRequestCtrlCExitsImmediately(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "intro-ui",
			Title:   "Intro",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})
	m = updated.(*Model)

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = updated.(*Model)
	if cmd == nil {
		t.Fatal("ctrl+c should quit immediately while live UI is active")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected ctrl+c command to quit, got %T", cmd())
	}
	if m.quitConfirming {
		t.Fatal("ctrl+c should not enter quit confirmation while live UI is active")
	}
	if !m.ExitRequested() {
		t.Fatal("ctrl+c should mark exit requested")
	}
	if m.liveUI == nil {
		t.Fatal("ctrl+c should not cancel the live UI step")
	}
	select {
	case got := <-reply:
		t.Fatalf("ctrl+c should not resolve UI step, got %+v", got)
	default:
	}
}

func TestLiveUIRequestKeepsFocusedButtonHighlight(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID: "intro-ui",
		Title:  "Intro",
		Actions: []model.UIAction{
			{Label: "Continue", Outcome: "continue"},
			{Label: "Stop", Outcome: "stop"},
		},
	})

	view := m.View()
	if seg := styledSegment(t, view, "Continue"); !hasBackground(seg) {
		t.Fatalf("embedded form should keep the focused button highlight, got %q", seg)
	}
	if seg := styledSegment(t, view, "Stop"); hasBackground(seg) {
		t.Fatalf("unfocused button should not carry a background, got %q", seg)
	}
}

func TestLiveUIRequestKeepsFocusHighlightWhenNarrowPaneWraps(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID: "intro-ui",
		Title:  "Intro",
		Inputs: []model.UIInput{{
			Kind:    "single_select",
			ID:      "cli",
			Prompt:  "CLI",
			Options: []string{"claude with a very long name", "codex"},
		}},
		Actions: []model.UIAction{
			{Label: "Continue", Outcome: "continue"},
			{Label: "Stop", Outcome: "stop"},
		},
	})
	// A 23-column detail pane leaves 20 columns for the form body, so both
	// the focused option and the button row must wrap.
	const paneWidth = 23

	view := strings.Join(m.liveUIDetailLines(paneWidth), "\n")
	for _, word := range []string{"claude", "name"} {
		if seg := styledSegment(t, view, word); !hasBackground(seg) {
			t.Fatalf("wrapped focused option should keep its highlight on %q, got %q\n%s", word, seg, tuistyle.Sanitize(view))
		}
	}
	if seg := styledSegment(t, view, "codex"); hasBackground(seg) {
		t.Fatalf("unfocused option should not carry a background, got %q", seg)
	}

	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(*Model)
	view = strings.Join(m.liveUIDetailLines(paneWidth), "\n")
	assertFormFitsPane(t, view, paneWidth)
	if seg := styledSegment(t, view, "Continue"); !hasBackground(seg) {
		t.Fatalf("wrapped focused button should keep its highlight, got %q\n%s", seg, tuistyle.Sanitize(view))
	}
	if seg := styledSegment(t, view, "Stop"); hasBackground(seg) {
		t.Fatalf("unfocused button should not carry a background, got %q", seg)
	}
	if seg := styledSegment(t, view, "name"); hasBackground(seg) {
		t.Fatalf("highlight should not leak past the option once focus moves, got %q", seg)
	}
}

func TestLiveUIRequestKeepsHighlightOnHyphenatedLabelInNarrowPane(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID:  "intro-ui",
		Title:   "Intro",
		Actions: []model.UIAction{{Label: "12345678901234567-x", Outcome: "continue"}},
	})
	const paneWidth = 22

	view := strings.Join(m.liveUIDetailLines(paneWidth), "\n")
	assertFormFitsPane(t, view, paneWidth)
	for _, part := range []string{"12345678901234567", "-x"} {
		if seg := styledSegment(t, view, part); !hasBackground(seg) {
			t.Fatalf("wrapped hyphenated label should keep its highlight on %q, got %q\n%s", part, seg, tuistyle.Sanitize(view))
		}
	}
}

// The screen lines that scrolling and the Enter check use for a form line
// must be the lines that actually show it, including in panes narrower than
// the detail document's minimum width.
func TestLiveUIDetailMapsFormLinesToRenderedLines(t *testing.T) {
	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID: "intro-ui",
		Title:  "Intro",
		Inputs: []model.UIInput{{
			Kind:    "single_select",
			ID:      "cli",
			Prompt:  "CLI",
			Options: []string{"claude", "codex"},
		}},
		Actions: []model.UIAction{
			{Label: "Continue", Outcome: "continue"},
			{Label: "Stop", Outcome: "stop"},
		},
	})
	noSpace := strings.NewReplacer(" ", "")
	for _, paneWidth := range []int{8, 23} {
		lines, _, span := m.liveUIDetail(paneWidth)
		if span == nil {
			t.Fatalf("pane %d: form is not rendered", paneWidth)
		}
		form, _ := m.liveUI.Render()
		for i, formLine := range strings.Split(form, "\n") {
			start, end := span(i)
			var shown strings.Builder
			for _, line := range lines[start : end+1] {
				shown.WriteString(strings.TrimPrefix(tuistyle.Sanitize(line), "▎ "))
			}
			if got, want := noSpace.Replace(shown.String()), noSpace.Replace(tuistyle.Sanitize(formLine)); got != want {
				t.Fatalf("pane %d: form line %d maps to screen lines %d-%d showing %q, want %q", paneWidth, i, start, end, got, want)
			}
		}
	}
}

func TestLiveUIRequestScrollsFocusedControlIntoView(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID: "intro-ui",
		Title:  "Intro",
		Body:   strings.Repeat("A long explanation that fills the pane. ", 40),
		Inputs: []model.UIInput{{
			Kind:    "single_select",
			ID:      "cli",
			Prompt:  "CLI",
			Options: append(append([]string{"claude"}, fillerOptions(14)...), "codex"),
		}},
		Actions: []model.UIAction{
			{Label: "Continue", Outcome: "continue"},
			{Label: "Stop", Outcome: "stop"},
		},
	})
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 20})
	m = updated.(*Model)
	m.followActive = true
	m.followTail = true

	steps := []struct {
		key     tea.KeyMsg
		focused string
	}{
		{tea.KeyMsg{Type: tea.KeyTab}, "Continue"},
		{tea.KeyMsg{Type: tea.KeyRight}, "Stop"},
		{tea.KeyMsg{Type: tea.KeyShiftTab}, "Continue"},
		{tea.KeyMsg{Type: tea.KeyShiftTab}, "claude"},
	}
	for _, step := range steps {
		updated, _ = m.Update(step.key)
		m = updated.(*Model)
		if seg := styledSegment(t, m.View(), step.focused); !hasBackground(seg) {
			t.Fatalf("after %s, focused %q should be on screen with its highlight, got %q", step.key, step.focused, seg)
		}
	}
	// Bringing claude back into view scrolled up, which is not the user
	// scrolling: the workflow must keep following.
	if !m.followActive || !m.followTail {
		t.Fatalf("form focus scrolling changed follow state: active=%v tail=%v", m.followActive, m.followTail)
	}

	// Scroll the form back to its top, then move focus to the actions again.
	for i := 0; i < 100; i++ {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
		m = updated.(*Model)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(*Model)
	if seg := styledSegment(t, m.View(), "Continue"); !hasBackground(seg) {
		t.Fatalf("tab from a scrolled-up form should bring Continue on screen, got %q", seg)
	}
}

func TestLiveUIRequestScrollsFocusedButtonOfWrappedRowIntoView(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	actions := make([]model.UIAction, 8)
	for i := range actions {
		actions[i] = model.UIAction{Label: fmt.Sprintf("Action %d", i+1), Outcome: fmt.Sprintf("action_%d", i+1)}
	}
	m := liveUIFormModel(t, &model.UIStepRequest{StepID: "intro-ui", Title: "Intro", Actions: actions})
	// A 30-column terminal leaves a 20-column detail pane, and 14 rows leave
	// a 5-line viewport: the eight buttons cannot share one screen.
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 30, Height: 14})
	m = updated.(*Model)

	for i := range actions {
		if i > 0 {
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
			m = updated.(*Model)
		}
		label := actions[i].Label
		if seg := styledSegment(t, m.View(), label); !hasBackground(seg) {
			t.Fatalf("focused %q should be on screen with its highlight, got %q", label, seg)
		}
	}
	for i := len(actions) - 2; i >= 0; i-- {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
		m = updated.(*Model)
		label := actions[i].Label
		if seg := styledSegment(t, m.View(), label); !hasBackground(seg) {
			t.Fatalf("focused %q should be on screen with its highlight, got %q", label, seg)
		}
	}
}

func TestLiveUIRequestKeepsFocusedControlInViewAfterResize(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID: "intro-ui",
		Title:  "Intro",
		Body:   strings.Repeat("A long explanation that fills the pane. ", 12),
		Actions: []model.UIAction{
			{Label: "Continue", Outcome: "continue"},
			{Label: "Stop", Outcome: "stop"},
		},
	})
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	m = updated.(*Model)
	if seg := styledSegment(t, m.View(), "Continue"); !hasBackground(seg) {
		t.Fatalf("focused Continue should be on screen before the resize, got %q", seg)
	}

	updated, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 16})
	m = updated.(*Model)
	if seg := styledSegment(t, m.View(), "Continue"); !hasBackground(seg) {
		t.Fatalf("focused Continue should stay on screen after the terminal shrinks, got %q", seg)
	}
}

func TestLiveUIRequestKeepsWideCharacterButtonsWholeInNarrowPane(t *testing.T) {
	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID: "intro-ui",
		Title:  "Intro",
		Actions: []model.UIAction{
			{Label: "🇺🇸 USA", Outcome: "usa"},
			{Label: "🇬🇧 UK", Outcome: "uk"},
		},
	})
	// The form body gets 20 columns. Each button fits on its own, but the
	// pair is 21 columns once each flag counts as two.
	view := tuistyle.Sanitize(strings.Join(m.liveUIDetailLines(23), "\n"))
	for _, button := range []string{"[ 🇺🇸 USA ]", "[ 🇬🇧 UK ]"} {
		if !strings.Contains(view, button) {
			t.Fatalf("button %q should stay whole on one line, got:\n%s", button, view)
		}
	}
}

func TestLiveUIRequestOpensFormAtTopAndEnterRevealsOffscreenFocus(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: root}
	build := &StepNode{ID: "build", Type: NodeShell, Status: StatusPending, Parent: root}
	root.Children = []*StepNode{pick, build}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true
	m.followActive = true
	m.followTail = true
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(*Model)

	reply := make(chan model.UIStepResult, 1)
	updated, _ = m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID: "intro-ui",
			Title:  "Intro",
			Body:   strings.Repeat("A long explanation that fills the pane. ", 40),
			Actions: []model.UIAction{
				{Label: "Continue", Outcome: "continue"},
				{Label: "Stop", Outcome: "stop"},
			},
		},
		Reply: reply,
	})
	m = updated.(*Model)
	assertFormAtTop(t, m, "Intro", "a newly opened form")

	// Every way back to the form shows it from the top as well.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(*Model)
	if got := m.selectedNode(); got != build {
		t.Fatalf("selected node = %v, want build", got)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = updated.(*Model)
	assertFormAtTop(t, m, "Intro", "returning to the form's step")

	for i := 0; i < 100; i++ {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
		m = updated.(*Model)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	m = updated.(*Model)
	assertFormAtTop(t, m, "Intro", "jumping to the live step with l")

	// The first Enter only brings the offscreen Continue into view.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)
	if len(reply) != 0 || m.liveUI == nil {
		t.Fatal("enter on an offscreen focused action should not fire it")
	}
	if seg := styledSegment(t, m.View(), "Continue"); !hasBackground(seg) {
		t.Fatalf("enter should bring the focused Continue on screen, got %q", seg)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	select {
	case got := <-reply:
		if got.Outcome != "continue" {
			t.Fatalf("outcome = %q, want continue", got.Outcome)
		}
	default:
		t.Fatal("enter on a visible focused action should fire it")
	}
}

// A form that opens while follow was tailing a long step's output still opens
// at its title.
func TestLiveUIRequestOpensAtTopAfterFollowingAStepToItsEnd(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	build := &StepNode{ID: "build", Type: NodeShell, Status: StatusInProgress, Parent: root}
	confirm := &StepNode{ID: "confirm", Type: NodeUI, Status: StatusPending, Parent: root}
	root.Children = []*StepNode{build, confirm}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true
	m.followActive = true
	m.followTail = true
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.Update(liverun.StepStateMsg{ActiveStepPrefix: "[build]"})
	m.Update(liverun.OutputChunkMsg{StepPrefix: "[build]", Stream: "stdout", Bytes: []byte(strings.Repeat("build output\n", 200))})
	if m.selectedNode() != build || m.detailOffset == 0 {
		t.Fatalf("precondition: follow should show build's output at its end, selected=%v offset=%d", m.selectedNode(), m.detailOffset)
	}

	build.Status = StatusSuccess
	confirm.Status = StatusInProgress
	m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:     "confirm",
			StepPrefix: "[confirm]",
			Title:      "Confirm",
			Body:       strings.Repeat("A long explanation that fills the pane. ", 40),
			Actions:    []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	if m.selectedNode() != confirm {
		t.Fatalf("follow should select the form's step, got %v", m.selectedNode())
	}
	assertFormAtTop(t, m, "Confirm", "a form opened after following a step to its end")
}

func TestLiveUIRequestSinglePickerEnterChecksContinueNotOption(t *testing.T) {
	reply := make(chan model.UIStepResult, 1)
	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID: "pick-cli",
		Title:  "Pick CLI",
		Body:   "A long explanation that fills the pane.",
		Inputs: []model.UIInput{{
			Kind:    "single_select",
			ID:      "cli",
			Prompt:  "CLI",
			Options: append([]string{"claude"}, fillerOptions(30)...),
		}},
		Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
	})
	m.liveUIReply = reply
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(*Model)
	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "▶ claude") || strings.Contains(view, "[ Continue ]") {
		t.Fatalf("precondition: the focused option is on screen and Continue is not, got:\n%s", view)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)
	if len(reply) != 0 || m.liveUI == nil {
		t.Fatal("enter should not submit through an offscreen Continue while the option is visible")
	}
	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "[ Continue ]") {
		t.Fatalf("enter should bring Continue on screen, got:\n%s", view)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	select {
	case got := <-reply:
		if got.Outcome != "continue" || got.Inputs["cli"] != "claude" {
			t.Fatalf("result = %+v, want continue with claude", got)
		}
	default:
		t.Fatal("enter with Continue on screen should submit")
	}
}

func TestLiveUIRequestEnterOnOffscreenInputMovesFocus(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	reply := make(chan model.UIStepResult, 1)
	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID: "pick-cli",
		Title:  "Pick CLI",
		Body:   strings.Repeat("A long explanation that fills the pane. ", 80),
		Inputs: []model.UIInput{{
			Kind:    "single_select",
			ID:      "cli",
			Prompt:  "CLI",
			Options: []string{"claude", "codex"},
		}},
		Actions: []model.UIAction{
			{Label: "Continue", Outcome: "continue"},
			{Label: "Cancel", Outcome: "cancel"},
		},
	})
	m.liveUIReply = reply
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(*Model)
	assertFormAtTop(t, m, "Pick CLI", "a long form")

	// Enter on an input only moves focus, so it is never held back.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)
	if len(reply) != 0 || m.liveUI == nil {
		t.Fatal("enter on an input should move focus without submitting")
	}
	if seg := styledSegment(t, m.View(), "Continue"); !hasBackground(seg) {
		t.Fatalf("enter should move focus to Continue and show it, got %q", seg)
	}
}

func TestLiveUIRequestFirstTerminalSizeKeepsFormAtTop(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true
	// The terminal has not reported its size yet.
	m.termWidth, m.termHeight = 0, 0

	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "intro-ui",
			Title:   "Intro",
			Body:    strings.Repeat("A long explanation that fills the pane. ", firstSizeBodySentences),
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)
	if !strings.Contains(tuistyle.Sanitize(m.View()), "[ Continue ]") {
		t.Fatalf("precondition: Continue fits the fallback layout, got:\n%s", tuistyle.Sanitize(m.View()))
	}

	updated, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(*Model)
	assertFormAtTop(t, m, "Intro", "the first terminal size")
}

// firstSizeBodySentences makes a body whose Continue fits the fallback
// layout but falls below an 80x24 terminal.
const firstSizeBodySentences = 20

// assertFormAtTop fails unless the live form shows its title.
// assertFormAtTop fails unless the detail pane shows its document from the
// first line and the form's first line is its title.
func assertFormAtTop(t *testing.T, m *Model, title, when string) {
	t.Helper()
	view := tuistyle.Sanitize(m.View())
	top := tuistyle.Sanitize(m.liveUIDetailLines(m.rightPaneWidth())[0])
	if !strings.Contains(view, top) {
		t.Fatalf("%s should show the detail from its first line %q, got:\n%s", when, top, view)
	}
	rows := strings.Split(view, "\n")
	label := slices.IndexFunc(rows, func(row string) bool { return strings.HasSuffix(row, "▎ "+currentFormLabel) })
	if label < 0 || label+1 >= len(rows) || !strings.HasSuffix(rows[label+1], "▎ "+title) {
		t.Fatalf("%s should show the title %q as the form's first line, got:\n%s", when, title, view)
	}
}

func fillerOptions(n int) []string {
	options := make([]string, n)
	for i := range options {
		options[i] = fmt.Sprintf("option %02d", i+1)
	}
	return options
}

// assertFormFitsPane fails when a form line is wider than the detail pane,
// where the renderer would clip it and drop its styling.
func assertFormFitsPane(t *testing.T, view string, paneWidth int) {
	t.Helper()
	for _, line := range strings.Split(view, "\n") {
		if !strings.HasPrefix(tuistyle.Sanitize(line), "▎") {
			continue
		}
		if w := lipgloss.Width(line); w > paneWidth {
			t.Fatalf("line is %d columns, wider than the %d-column pane: %q", w, paneWidth, tuistyle.Sanitize(line))
		}
	}
}

func liveUIFormModel(t *testing.T, req *model.UIStepRequest) *Model {
	t.Helper()
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: req.StepID, Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true

	updated, _ := m.Update(&liverun.UIRequestMsg{Request: *req, Reply: make(chan model.UIStepResult, 1)})
	return updated.(*Model)
}

var backgroundSGR = regexp.MustCompile(`\x1b\[(?:\d+;)*48;`)

// hasBackground reports whether s contains an SGR sequence that sets a
// background color.
func hasBackground(s string) bool {
	return backgroundSGR.MatchString(s)
}

// lineWithText returns the rendered line showing text, failing the test when
// text is not on screen.
func lineWithText(t *testing.T, view, text string) string {
	t.Helper()
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(tuistyle.Sanitize(line), text) {
			return line
		}
	}
	t.Fatalf("%q is not rendered:\n%s", text, tuistyle.Sanitize(view))
	return ""
}

// styledSegment returns the styling in effect for text on its line: every
// SGR sequence since the last reset before it, followed by text.
func styledSegment(t *testing.T, view, text string) string {
	t.Helper()
	line := lineWithText(t, view, text)
	idx := strings.Index(line, text)
	if idx < 0 {
		t.Fatalf("%q is split by styling in line %q", text, line)
	}
	prefix := line[:idx]
	var active []string
	for _, sgr := range sgrSequence.FindAllString(prefix, -1) {
		if sgr == "\x1b[0m" || sgr == "\x1b[m" {
			active = active[:0]
			continue
		}
		active = append(active, sgr)
	}
	return strings.Join(active, "") + text
}

var sgrSequence = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestLiveUIRequestEscUsesRunViewQuitConfirmationAtTopLevel(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "intro-ui", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "intro-ui",
			Title:   "Intro",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})
	m = updated.(*Model)

	view := tuistyle.Sanitize(m.View())
	if strings.Contains(view, "esc cancel") {
		t.Fatalf("live UI help should not advertise esc cancel inside run view:\n%s", view)
	}
	if !strings.Contains(view, "esc quit") {
		t.Fatalf("top-level live UI help should advertise esc quit:\n%s", view)
	}

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*Model)
	if cmd != nil {
		t.Fatal("esc should show quit confirmation before quitting")
	}
	if !m.quitConfirming {
		t.Fatal("esc should enter quit confirmation while live UI is active at top level")
	}
	if m.liveUI == nil {
		t.Fatal("esc should not resolve the live UI step")
	}
	select {
	case got := <-reply:
		t.Fatalf("esc should not resolve UI step, got %+v", got)
	default:
	}
}

func TestLiveUIRequestKeepsStepNavigationKeysActive(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: root}
	build := &StepNode{ID: "build", Type: NodeSubWorkflow, Status: StatusPending, Parent: root}
	buildChild := &StepNode{ID: "compile", Type: NodeShell, Status: StatusPending, Parent: build}
	build.Children = []*StepNode{buildChild}
	root.Children = []*StepNode{pick, build}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "pick-scope",
			Title:   "Pick Scope",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})
	m = updated.(*Model)

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(*Model)

	if got := m.selectedNode(); got != build {
		t.Fatalf("selected node = %v, want build", got)
	}
	if m.liveUI == nil {
		t.Fatal("live UI should remain pending after step navigation")
	}
	view := tuistyle.Sanitize(m.View())
	if strings.Contains(view, "Pick Scope") {
		t.Fatalf("selected non-UI step should show normal run-view details, not the live UI form:\n%s", view)
	}
	if !strings.Contains(view, "enter drill") {
		t.Fatalf("run-view navigation help should be restored away from active UI step:\n%s", view)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)
	if got := m.currentContainer(); got != build {
		t.Fatalf("enter should drill into selected sub-workflow while live UI is pending, got %v", got)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*Model)
	if got := m.currentContainer(); got != root {
		t.Fatalf("esc should navigate back while selected away from live UI, got %v", got)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = updated.(*Model)
	if got := m.selectedNode(); got != pick {
		t.Fatalf("selected node = %v, want pick after navigating back to live UI", got)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)

	select {
	case got := <-reply:
		if got.Outcome != "continue" {
			t.Fatalf("outcome = %q, want continue", got.Outcome)
		}
	default:
		t.Fatal("expected live UI result after returning to active UI step")
	}
	if m.liveUI != nil {
		t.Fatal("live UI should clear after action")
	}
}

func TestNestedLiveUIRequestUsesRunViewNavigationOutsideActiveAncestor(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	setup := &StepNode{ID: "setup", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: root}
	done := &StepNode{ID: "done", Type: NodeShell, Status: StatusPending, Parent: root}
	pick := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: setup}
	afterPick := &StepNode{ID: "after-pick", Type: NodeShell, Status: StatusPending, Parent: setup}
	setup.Children = []*StepNode{pick, afterPick}
	root.Children = []*StepNode{setup, done}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.followActive = true
	m.followTail = true

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "pick-scope",
			Title:   "Pick Scope",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})
	m = updated.(*Model)

	if got := m.selectedNode(); got != pick {
		t.Fatalf("selected node = %v, want nested active UI leaf", got)
	}
	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "Pick Scope") {
		t.Fatalf("active UI should render while its current-level ancestor is selected:\n%s", view)
	}
	if view := tuistyle.Sanitize(m.View()); strings.Contains(view, "d drill") {
		t.Fatalf("live UI help must not advertise d as drill:\n%s", view)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)
	if got := m.currentContainer(); got != setup {
		t.Fatalf("enter should drill into selected sub-workflow while live UI is active, got %v", got)
	}
	if m.liveUI == nil {
		t.Fatal("live UI should remain pending after drilling into its parent")
	}
	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "Pick Scope") {
		t.Fatalf("active UI should remain visible after drilling into its parent:\n%s", view)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*Model)
	if got := m.currentContainer(); got != root {
		t.Fatalf("esc should navigate back after selecting away from nested live UI, got %v", got)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(*Model)
	if got := m.selectedNode(); got != done {
		t.Fatalf("selected node = %v, want done", got)
	}
	if view := tuistyle.Sanitize(m.View()); strings.Contains(view, "Pick Scope") {
		t.Fatalf("nested live UI should not keep owning detail pane after navigating away:\n%s", view)
	}

	select {
	case got := <-reply:
		t.Fatalf("UI step resolved unexpectedly: %+v", got)
	default:
	}
}

func TestNestedLiveUIRequestEscDrillsOutWhenVisible(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	setup := &StepNode{ID: "setup", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: root}
	pick := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: setup}
	afterPick := &StepNode{ID: "after-pick", Type: NodeShell, Status: StatusPending, Parent: setup}
	setup.Children = []*StepNode{pick, afterPick}
	root.Children = []*StepNode{setup}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "pick-scope",
			Title:   "Pick Scope",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: reply,
	})
	m = updated.(*Model)

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)
	if got := m.currentContainer(); got != setup {
		t.Fatalf("enter should drill into setup, got %v", got)
	}
	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "esc back") {
		t.Fatalf("drilled live UI help should show esc back:\n%s", view)
	}
	if strings.Contains(view, "esc cancel") {
		t.Fatalf("drilled live UI help should not show esc cancel:\n%s", view)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*Model)
	if got := m.currentContainer(); got != root {
		t.Fatalf("esc should drill out to root, got %v", got)
	}
	if m.liveUI == nil {
		t.Fatal("esc drill-out should leave live UI pending")
	}
	select {
	case got := <-reply:
		t.Fatalf("esc drill-out should not resolve UI step, got %+v", got)
	default:
	}
}

func TestLiveUIRequestLFollowReturnsToActiveUIAcrossDrillDepth(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	setup := &StepNode{ID: "setup", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: root}
	other := &StepNode{ID: "other", Type: NodeSubWorkflow, Status: StatusPending, Parent: root}
	pick := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: setup}
	afterPick := &StepNode{ID: "after-pick", Type: NodeShell, Status: StatusPending, Parent: setup}
	otherChild := &StepNode{ID: "other-child", Type: NodeShell, Status: StatusPending, Parent: other}
	setup.Children = []*StepNode{pick, afterPick}
	other.Children = []*StepNode{otherChild}
	root.Children = []*StepNode{setup, other}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.followActive = true
	m.followTail = true

	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "pick-scope",
			Title:   "Pick Scope",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(*Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(*Model)
	if got := m.currentContainer(); got != other {
		t.Fatalf("test setup should drill into other workflow, got %v", got)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(*Model)

	if got := m.selectedNode(); got != pick {
		t.Fatalf("l should select active UI step, got %v", got)
	}
	if got := m.currentContainer(); got != root {
		t.Fatalf("l should return to root manual scope, got %v", got)
	}
	if !m.followActive || !m.followTail {
		t.Fatal("l should re-enable auto-follow")
	}
	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "Pick Scope") {
		t.Fatalf("l should show active live UI again:\n%s", view)
	}
}

func TestLiveUIRequestLFollowWorksWhileUIVisible(t *testing.T) {
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	pick := &StepNode{ID: "pick-scope", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{pick}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.followActive = false

	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:  "pick-scope",
			Title:   "Pick Scope",
			Actions: []model.UIAction{{Label: "Continue", Outcome: "continue"}},
		},
		Reply: make(chan model.UIStepResult, 1),
	})
	m = updated.(*Model)
	m.followActive = false

	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "l follow") {
		t.Fatalf("live UI help should show l follow when auto-follow is off:\n%s", view)
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(*Model)
	if !m.followActive || !m.followTail {
		t.Fatal("l should re-enable auto-follow while live UI is visible")
	}
}

func TestLiveFollowRepairEntersInlineRepairAgent(t *testing.T) {
	wf := fixtureRepairPlanChange()
	tree := BuildTree(&wf, fixturePath("openspec/plan-change-v1.0.yaml"))
	applyFixtureAudit(t, tree, inProgressInlineRepairAuditFixture())

	m := newTestModel(tree, FromLiveRun)
	m.running = true
	m.followActive = true
	m.activeStepPrefix = "[check-plan, attempt:1, repair]"
	m.applyAutoFollowCursor()

	check := childByID(tree.Root, "check-plan")
	repair := tree.FindByPrefix("[check-plan, attempt:1, repair]")
	if repair == nil {
		t.Fatal("inline repair agent node missing")
	}
	if got := m.selectedNode(); got != repair {
		t.Fatalf("selected node = %v, want the repair agent row", got)
	}
	if len(m.path) != 1 || m.path[0] != tree.Root {
		t.Fatalf("auto-follow changed the manual scope: %#v", m.path)
	}
	_, suffix := stepRowLabel(check)
	if suffix != " (repairing 1/1)" {
		t.Fatalf("check suffix = %q", suffix)
	}

	rows := []string{}
	for _, row := range m.buildProjectedRenderedRows() {
		rows = append(rows, stripANSI(row.text))
	}
	joined := strings.Join(rows, "\n")
	if !strings.Contains(joined, "attempt 1") || !strings.Contains(joined, "repair 1") {
		t.Fatalf("attempt children were not expanded inline:\n%s", joined)
	}
}

func TestLiveFollowRepairEntersReplayedStepUnderRerun(t *testing.T) {
	wf := fixtureRepairImplementChange()
	tree := BuildTree(&wf, fixturePath("openspec/implement-change-v1.0.yaml"))
	applyFixtureAudit(t, tree, inProgressRerunAuditFixture())

	m := newTestModel(tree, FromLiveRun)
	m.running = true
	m.followActive = true
	m.activeStepPrefix = "[verify-draft-pr, attempt:1, open-draft-pr]"
	m.applyAutoFollowCursor()

	replayed := tree.FindByPrefix("[verify-draft-pr, attempt:1, open-draft-pr]")
	if replayed == nil {
		t.Fatal("replayed step node missing")
	}
	if got := m.selectedNode(); got != replayed {
		t.Fatalf("selected node = %v, want the replayed step under rerun 1", got)
	}
	if len(m.path) != 1 || m.path[0] != tree.Root {
		t.Fatalf("auto-follow changed the breadcrumb scope: %#v", m.path)
	}
	if replayed.Parent == nil || replayed.Parent.ID != "rerun 1" {
		t.Fatalf("replayed step parent = %v", replayed.Parent)
	}
}

func TestLiveFollowRepairRecoveryCollapsesToCheckAndMovesOn(t *testing.T) {
	wf := fixtureRepairImplementChange()
	tree := BuildTree(&wf, fixturePath("openspec/implement-change-v1.0.yaml"))
	applyFixtureAudit(t, tree, recoveredRerunAuditFixture())

	m := newTestModel(tree, FromLiveRun)
	m.running = true
	m.followActive = true
	m.activeStepPrefix = "[finalize]"
	m.applyAutoFollowCursor()

	check := childByID(tree.Root, "verify-draft-pr")
	if check.Status != StatusSuccess {
		t.Fatalf("recovered check status = %v", check.Status)
	}
	_, suffix := stepRowLabel(check)
	if suffix != " (repaired 1/1)" {
		t.Fatalf("check suffix = %q", suffix)
	}
	finalize := childByID(tree.Root, "finalize")
	if got := m.selectedNode(); got != finalize {
		t.Fatalf("selected node = %v, want the next peer step", got)
	}
	rows := []string{}
	for _, row := range m.buildProjectedRenderedRows() {
		rows = append(rows, stripANSI(row.text))
	}
	joined := strings.Join(rows, "\n")
	if strings.Contains(joined, "attempt 1") || strings.Contains(joined, "rerun 1") {
		t.Fatalf("attempt children stayed expanded after recovery:\n%s", joined)
	}
}

// documentApprovalModel opens a document approval in a live run, then
// selects the step before it, so the approval is pending but not visible.
func documentApprovalModel(t *testing.T, document, body string) (*Model, chan model.UIStepResult, *StepNode) {
	t.Helper()
	root := &StepNode{ID: "workflow", Type: NodeRoot, Status: StatusInProgress}
	draft := &StepNode{ID: "draft", Type: NodeShell, Status: StatusSuccess, Parent: root}
	approval := &StepNode{ID: "approve-brief", Type: NodeUI, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{draft, approval}
	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.altScreen = true
	m.running = true
	m.followActive = true
	m.followTail = true

	reply := make(chan model.UIStepResult, 1)
	updated, _ := m.Update(&liverun.UIRequestMsg{
		Request: model.UIStepRequest{
			StepID:   "approve-brief",
			Title:    "Approve the brief",
			Body:     body,
			Document: document,
			Actions: []model.UIAction{
				{Label: "Reject", Outcome: "reject"},
				{Label: "Approve", Outcome: model.UIApproveOutcome},
			},
		},
		Reply: reply,
	})
	m = updated.(*Model)
	if m.selectedNode() != approval {
		t.Fatalf("setup: selected %v, want the approval step", m.selectedNode())
	}
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyUp})
	if m.selectedNode() != draft {
		t.Fatalf("setup: selected %v, want draft", m.selectedNode())
	}
	return m, reply, approval
}

func pressKey(m *Model, key tea.KeyMsg) *Model {
	updated, _ := m.Update(key)
	return updated.(*Model)
}

func runeKey(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

func writeDocument(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "brief.md")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLiveDocumentApprovalApprovesWithOneKeyFromAnyRow(t *testing.T) {
	m, reply, _ := documentApprovalModel(t, writeDocument(t, "brief\n"), "")

	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "a approve") {
		t.Fatalf("a pending approval should advertise its approve key on any row:\n%s", view)
	}

	m = pressKey(m, runeKey('a'))

	select {
	case got := <-reply:
		if got.Outcome != model.UIApproveOutcome {
			t.Fatalf("outcome = %q, want approve even though Reject is the focused button", got.Outcome)
		}
	default:
		t.Fatal("a should approve the pending document")
	}
	if m.liveUI != nil {
		t.Fatal("live UI state should clear after approval")
	}
	if view := tuistyle.Sanitize(m.View()); strings.Contains(view, "a approve") {
		t.Fatalf("approve key should leave the help once the approval resolves:\n%s", view)
	}
}

func TestLiveUIRequestWithoutDocumentHasNoApproveKey(t *testing.T) {
	m := liveUIFormModel(t, &model.UIStepRequest{
		StepID:  "pick",
		Title:   "Pick",
		Actions: []model.UIAction{{Label: "Approve", Outcome: model.UIApproveOutcome}},
	})
	reply := make(chan model.UIStepResult, 1)
	m.liveUIReply = reply

	if view := tuistyle.Sanitize(m.View()); strings.Contains(view, "a approve") || strings.Contains(view, "p preview") {
		t.Fatalf("a form without a document should not advertise approval keys:\n%s", view)
	}
	m = pressKey(m, runeKey('a'))
	select {
	case got := <-reply:
		t.Fatalf("a resolved a form without a document: %+v", got)
	default:
	}
	if m.liveUI == nil {
		t.Fatal("form without a document should stay pending")
	}
}

func TestLiveDocumentApprovalPreviewShowsDocumentBesideForm(t *testing.T) {
	doc := writeDocument(t, "# Brief\n\nShip the approve key.\n")
	m, reply, approval := documentApprovalModel(t, doc, "")

	m = pressKey(m, runeKey('p'))

	if m.selectedNode() != approval {
		t.Fatalf("preview should select the approval step, got %v", m.selectedNode())
	}
	view := tuistyle.Sanitize(m.View())
	// The temporary path wraps in the pane, so only its file name is checked.
	for _, want := range []string{"Document:", "brief.md", "Document preview", "Ship the approve key.", "p hide preview", "a approve"} {
		if !strings.Contains(view, want) {
			t.Fatalf("preview view missing %q:\n%s", want, view)
		}
	}
	if strings.Index(view, "Current form") > strings.Index(view, "Document preview") {
		t.Fatalf("preview should follow the form, not displace it:\n%s", view)
	}

	m = pressKey(m, runeKey('p'))
	if view := tuistyle.Sanitize(m.View()); strings.Contains(view, "Ship the approve key.") || !strings.Contains(view, "p preview") {
		t.Fatalf("second p should hide the preview:\n%s", view)
	}
	select {
	case got := <-reply:
		t.Fatalf("previewing resolved the approval: %+v", got)
	default:
	}
}

func TestLiveDocumentApprovalPreviewScrollsBelowATallForm(t *testing.T) {
	evidence := strings.Repeat("- evidence line\n", 80)
	m, _, _ := documentApprovalModel(t, writeDocument(t, "Ship the approve key.\n"), evidence)

	m = pressKey(m, runeKey('p'))

	view := tuistyle.Sanitize(m.View())
	if !strings.Contains(view, "Document preview") || !strings.Contains(view, "Ship the approve key.") {
		t.Fatalf("preview below a tall form should be scrolled into view:\n%s", view)
	}
}

func TestLiveDocumentApprovalPreviewReloadsIntoViewAfterEditor(t *testing.T) {
	t.Setenv("VISUAL", "true")
	doc := writeDocument(t, "first draft\n")
	m, _, approval := documentApprovalModel(t, doc, "")
	// The editor is opened from another row, where the open preview is
	// off screen.
	m = pressKey(pressKey(m, runeKey('p')), tea.KeyMsg{Type: tea.KeyUp})

	updated, cmd := m.Update(runeKey('o'))
	m = updated.(*Model)
	if cmd == nil {
		t.Fatal("o should hand the terminal to the editor")
	}
	if err := os.WriteFile(doc, []byte("edited in the editor\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	updated, _ = m.Update(documentEditorClosedMsg{})
	m = updated.(*Model)

	if m.selectedNode() != approval {
		t.Fatalf("the refreshed preview should select the approval step, got %v", m.selectedNode())
	}
	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "edited in the editor") || strings.Contains(view, "first draft") {
		t.Fatalf("preview should show the document as the editor left it:\n%s", view)
	}
}

func TestLiveDocumentApprovalOpenWithoutEditorExplainsWhy(t *testing.T) {
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	m, _, _ := documentApprovalModel(t, writeDocument(t, "brief\n"), "")

	updated, cmd := m.Update(runeKey('o'))
	m = updated.(*Model)

	if cmd != nil {
		t.Fatal("o without an editor should not start a process")
	}
	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "$EDITOR") {
		t.Fatalf("o without an editor should say how to set one:\n%s", view)
	}
}

func TestLiveDocumentApprovalNoticeSanitizesTheDocumentPath(t *testing.T) {
	// The path is used as named, so a terminal escape in a file name reaches
	// the error the notice shows.
	name := "\x1b]0;retitled\x07brief.md"
	missing := filepath.Join(t.TempDir(), name)
	m, _, _ := documentApprovalModel(t, missing, "")

	m = pressKey(m, runeKey('p'))

	view := m.View()
	if !strings.Contains(view, "cannot preview document") {
		t.Fatalf("a failed preview should say why:\n%s", view)
	}
	if strings.Contains(view, "\x1b]0;") || strings.Contains(view, "\x07") {
		t.Fatalf("the notice passed the path's escape sequence to the terminal:\n%q", view)
	}
}

func TestDocumentEditorCommandRunsVisualElseEditorWithQuotedArguments(t *testing.T) {
	visual, visualArgs := recordingEditor(t)
	editor, editorArgs := recordingEditor(t)
	doc := "/work/my brief.md"
	env := map[string]string{"VISUAL": "'" + visual + "' --wait", "EDITOR": "'" + editor + "'"}
	run := func() {
		t.Helper()
		cmd, ok := documentEditorCommand(doc, func(key string) string { return env[key] })
		if !ok {
			t.Fatal("documentEditorCommand() found no editor")
		}
		if err := cmd.Run(); err != nil {
			t.Fatalf("editor command failed: %v", err)
		}
	}

	run()
	if diff := cmp.Diff([]string{"--wait", doc}, waitForEditorArgs(t, visualArgs)); diff != "" {
		t.Fatalf("$VISUAL args mismatch (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(editorArgs); !os.IsNotExist(err) {
		t.Fatalf("$EDITOR ran although $VISUAL is set: %v", err)
	}

	delete(env, "VISUAL")
	run()
	if diff := cmp.Diff([]string{doc}, waitForEditorArgs(t, editorArgs)); diff != "" {
		t.Fatalf("$EDITOR fallback args mismatch (-want +got):\n%s", diff)
	}
}

func TestLiveDocumentApprovalOpenLaunchesTheConfiguredEditor(t *testing.T) {
	editor, args := recordingEditor(t)
	t.Setenv("VISUAL", "'"+editor+"' --wait")
	doc := writeDocument(t, "brief\n")
	m, _, _ := documentApprovalModel(t, doc, "")

	p := tea.NewProgram(m, tea.WithInput(strings.NewReader("")), tea.WithOutput(io.Discard), tea.WithoutRenderer(), tea.WithoutSignalHandler())
	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()
	p.Send(runeKey('o'))
	got := waitForEditorArgs(t, args)
	p.Quit()
	if err := <-done; err != nil {
		t.Fatalf("run view program failed: %v", err)
	}

	if diff := cmp.Diff([]string{"--wait", doc}, got); diff != "" {
		t.Fatalf("o should open the document in $VISUAL (-want +got):\n%s", diff)
	}
}

// recordingEditor writes an editor script, in a directory whose name has a
// space, that records its arguments one per line. It returns the script and
// the path of the record.
func recordingEditor(t *testing.T) (script, record string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "my editor")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	script = filepath.Join(dir, "edit.sh")
	record = filepath.Join(dir, "args")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q && mv %q %q\n", record+".tmp", record+".tmp", record)
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script, record
}

func waitForEditorArgs(t *testing.T, record string) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(record)
		if err == nil {
			return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
		}
		if time.Now().After(deadline) {
			t.Fatalf("the editor was not launched: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLiveDocumentApprovalRefusesARevisionThePreviewDidNotShow(t *testing.T) {
	enter := func(m *Model) *Model { return pressKey(m, tea.KeyMsg{Type: tea.KeyEnter}) }
	tests := []struct {
		name    string
		body    string
		focus   func(*testing.T, *Model) *Model
		approve func(*Model) *Model
		// reapprove approves the refreshed preview; nil means approve.
		reapprove func(*Model) *Model
	}{
		{
			name:    "a key",
			focus:   func(_ *testing.T, m *Model) *Model { return m },
			approve: func(m *Model) *Model { return pressKey(m, runeKey('a')) },
		},
		{
			// The preview stays open but off screen on another row, so the
			// refreshed revision must be brought into view.
			name:    "a key from another row",
			focus:   func(_ *testing.T, m *Model) *Model { return pressKey(m, tea.KeyMsg{Type: tea.KeyUp}) },
			approve: func(m *Model) *Model { return pressKey(m, runeKey('a')) },
		},
		{
			name:    "Approve button",
			focus:   func(_ *testing.T, m *Model) *Model { return pressKey(m, tea.KeyMsg{Type: tea.KeyRight}) },
			approve: enter,
		},
		{
			// The pane is scrolled up until the preview below the focused
			// button is off screen. After the refusal the preview is in
			// view and the button is not, so Enter first scrolls back to it.
			name:      "Approve button above the preview",
			body:      strings.Repeat("- evidence line\n", 80),
			focus:     scrollPreviewBelowTheApproveButton,
			approve:   enter,
			reapprove: func(m *Model) *Model { return enter(enter(m)) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := writeDocument(t, "first draft\n")
			m, reply, approval := documentApprovalModel(t, doc, tt.body)
			m = tt.focus(t, pressKey(m, runeKey('p')))
			if err := os.WriteFile(doc, []byte("changed on disk\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			m = tt.approve(m)
			select {
			case got := <-reply:
				t.Fatalf("approved a revision the preview did not show: %+v", got)
			default:
			}
			if m.selectedNode() != approval {
				t.Fatalf("a refused approval should select the approval step, got %v", m.selectedNode())
			}
			view := tuistyle.Sanitize(m.View())
			for _, want := range []string{"changed on disk", "changed since"} {
				if !strings.Contains(view, want) {
					t.Fatalf("a refused approval should bring the refreshed preview into view and say why; missing %q:\n%s", want, view)
				}
			}
			if strings.Contains(view, "first draft") {
				t.Fatalf("the preview should no longer show the old revision:\n%s", view)
			}

			if tt.reapprove == nil {
				tt.reapprove = tt.approve
			}
			tt.reapprove(m)
			want := sha256.Sum256([]byte("changed on disk\n"))
			select {
			case got := <-reply:
				if got.Outcome != model.UIApproveOutcome || got.DocumentSHA256 != hex.EncodeToString(want[:]) {
					t.Fatalf("result = %+v, want approve of the refreshed revision %x", got, want)
				}
			default:
				t.Fatal("approving the refreshed preview should resolve the step")
			}
		})
	}
}

// scrollPreviewBelowTheApproveButton focuses the Approve button, then
// scrolls up until the preview's text is below the pane and only the form is
// on screen.
func scrollPreviewBelowTheApproveButton(t *testing.T, m *Model) *Model {
	t.Helper()
	m = pressKey(m, tea.KeyMsg{Type: tea.KeyRight})
	for range 100 {
		if !strings.Contains(tuistyle.Sanitize(m.View()), "first draft") {
			break
		}
		m = pressKey(m, runeKey('k'))
	}
	view := tuistyle.Sanitize(m.View())
	if strings.Contains(view, "first draft") || !strings.Contains(view, "Reject") {
		t.Fatalf("setup: want the buttons on screen and the preview text below the pane:\n%s", view)
	}
	return m
}

func TestLiveDocumentApprovalPreviewScrollIgnoresFormTextLikeItsLabel(t *testing.T) {
	body := "Document preview\n" + strings.Repeat("- evidence line\n", 80)
	m, _, _ := documentApprovalModel(t, writeDocument(t, "Ship the approve key.\n"), body)

	m = pressKey(m, runeKey('p'))

	if view := tuistyle.Sanitize(m.View()); !strings.Contains(view, "Ship the approve key.") {
		t.Fatalf("p should scroll to the preview, not to form text that reads like its label:\n%s", view)
	}
}

func TestReadDocumentPreviewKeepsLargeDocumentsOutOfMemory(t *testing.T) {
	doc := filepath.Join(t.TempDir(), "large.md")
	content := []byte(strings.Repeat("0123456789abcde\n", 1<<20)) // 16 MiB
	if err := os.WriteFile(doc, content, 0o600); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(content)

	// Not parallel: other tests must not allocate while this one measures.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	preview, err := readDocumentPreview(doc)
	runtime.ReadMemStats(&after)

	if err != nil {
		t.Fatal(err)
	}
	if preview.sha256 != hex.EncodeToString(want[:]) || !strings.HasSuffix(preview.text, "press o to open the whole document") {
		t.Fatalf("preview = %d bytes ending %q with hash %s; want a truncated preview of a file hashing to %x",
			len(preview.text), preview.text[max(0, len(preview.text)-60):], preview.sha256, want)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Fatalf("previewing a 16 MiB document allocated %d bytes; want the read capped", allocated)
	}
}
