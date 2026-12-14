package runview

import (
	"os"
	osexec "os/exec"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/codagent/agent-runner/internal/tuistyle"
)

const documentPreviewLabel = "Document preview"

// documentEditorClosedMsg reports that the editor opened on a pending
// approval's document has exited.
type documentEditorClosedMsg struct{ err error }

// pendingDocumentApproval reports whether the live run waits on a document
// approval.
func (m *Model) pendingDocumentApproval() bool {
	return m.liveUI != nil && m.liveUI.IsDocumentApproval()
}

// handleDocumentApprovalKey gives a pending document approval its keys
// wherever the selection is: a approves, p toggles an inline preview of the
// document and o opens it in the user's editor.
func (m *Model) handleDocumentApprovalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd, bool) {
	if !m.pendingDocumentApproval() {
		return m, nil, false
	}
	switch msg.String() {
	case "a":
		m.liveUI.Approve()
		m.resolveLiveUI()
		return m, nil, true
	case "p":
		m.toggleDocumentPreview()
		return m, nil, true
	case "o":
		cmd := m.openDocumentInEditor()
		return m, cmd, true
	}
	return m, nil, false
}

func (m *Model) documentApprovalHelpParts() []string {
	if !m.pendingDocumentApproval() {
		return nil
	}
	preview := "p preview"
	if m.documentPreviewShown {
		preview = "p hide preview"
	}
	return []string{"a approve", preview, "o open"}
}

// toggleDocumentPreview shows the document below the approval form, selecting
// the approval step so the preview is on screen, or hides it again.
func (m *Model) toggleDocumentPreview() {
	if m.documentPreviewShown {
		m.hideDocumentPreview()
		m.rebuildDetail()
		m.detailOffset = 0
		return
	}
	text, err := readDocumentPreview(m.liveUI.Document())
	if err != nil {
		m.notice = "cannot preview document: " + err.Error()
		return
	}
	m.documentPreview = text
	m.documentPreviewShown = true
	m.followLiveUI()
	m.rebuildDetail()
	m.scrollToDocumentPreview()
}

func (m *Model) hideDocumentPreview() {
	m.documentPreview = ""
	m.documentPreviewShown = false
}

// addDocumentPreview places the preview after the live form in the selected
// detail, so the form keeps its position at the top.
func (m *Model) addDocumentPreview(doc *detailDocument, node *StepNode) {
	if !m.documentPreviewShown || node == nil || node != m.liveUINode() {
		return
	}
	form := slices.IndexFunc(doc.sections, func(s detailSection) bool { return s.label == currentFormLabel })
	if form < 0 {
		return
	}
	preview := detailSection{label: documentPreviewLabel, kind: detailRailInput, body: m.documentPreview, copy: m.documentPreview}
	doc.sections = slices.Insert(doc.sections, form+1, preview)
}

// scrollToDocumentPreview brings the preview's label to the top of the
// detail pane.
func (m *Model) scrollToDocumentPreview() {
	lines := m.liveUIDetailLines(m.rightPaneWidth())
	isLabel := func(label string) func(string) bool {
		return func(line string) bool { return tuistyle.Sanitize(line) == "▎ "+label }
	}
	form := slices.IndexFunc(lines, isLabel(currentFormLabel))
	if form < 0 {
		return
	}
	if preview := slices.IndexFunc(lines[form:], isLabel(documentPreviewLabel)); preview >= 0 {
		m.detailOffset = form + preview
		m.clampDetailOffset(m.detailLineCount)
	}
}

// readDocumentPreview reads a document for the inline preview, keeping at
// most the run view's output limits from its start.
func readDocumentPreview(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text := string(content)
	truncated := false
	if len(text) > maxOutputBytes {
		text = text[:maxOutputBytes]
		truncated = true
	}
	if lines := strings.SplitAfter(text, "\n"); len(lines) > maxOutputLines {
		text = strings.Join(lines[:maxOutputLines], "")
		truncated = true
	}
	text = strings.TrimRight(text, "\n")
	if truncated {
		text += "\n… preview truncated; press o to open the whole document"
	}
	if text == "" {
		text = "(empty document)"
	}
	return text, nil
}

// openDocumentInEditor hands the terminal to the user's editor on the
// pending approval's document. The run view resumes when the editor exits.
func (m *Model) openDocumentInEditor() tea.Cmd {
	cmd, ok := documentEditorCommand(m.liveUI.Document(), os.Getenv)
	if !ok {
		m.notice = "set $VISUAL or $EDITOR to open the document, or press p to preview it here"
		return nil
	}
	return tea.ExecProcess(cmd, func(err error) tea.Msg { return documentEditorClosedMsg{err: err} })
}

// documentEditorCommand builds the command that opens path in $VISUAL, else
// $EDITOR. The variable is split on spaces, so it may carry arguments such
// as "code -w".
func documentEditorCommand(path string, getenv func(string) string) (*osexec.Cmd, bool) {
	for _, key := range []string{"VISUAL", "EDITOR"} {
		if fields := strings.Fields(getenv(key)); len(fields) > 0 {
			return osexec.Command(fields[0], append(fields[1:], path)...), true
		}
	}
	return nil, false
}

// handleDocumentEditorClosed reports an editor failure and refreshes a shown
// preview with what the editor left on disk.
func (m *Model) handleDocumentEditorClosed(msg documentEditorClosedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.notice = "editor failed: " + msg.err.Error()
	}
	if m.documentPreviewShown && m.pendingDocumentApproval() {
		text, err := readDocumentPreview(m.liveUI.Document())
		if err != nil {
			m.notice = "cannot preview document: " + err.Error()
			m.hideDocumentPreview()
		} else {
			m.documentPreview = text
		}
		m.rebuildDetail()
	}
	// Restoring the terminal after the editor does not re-enable mouse mode.
	return m, tea.EnableMouseCellMotion
}
