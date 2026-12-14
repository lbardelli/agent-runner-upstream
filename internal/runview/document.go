package runview

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math"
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

// previewedDocument is a pending approval's document as the inline preview
// read it: its text, capped at the run view's output limits, and the hash of
// the whole file, which identifies the revision an approval is recorded for.
type previewedDocument struct {
	text   string
	sha256 string
}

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
		if m.documentChangedSincePreview() {
			return m, nil, true
		}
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
	if m.documentPreview != nil {
		preview = "p hide preview"
	}
	return []string{"a approve", preview, "o open"}
}

// documentChangedSincePreview keeps an approval from being recorded against
// a revision the shown preview does not hold. When the document cannot be
// read, or has changed since the preview read it, it reports true, brings the
// reloaded preview on screen and says why; the user then approves what is
// shown.
func (m *Model) documentChangedSincePreview() bool {
	if m.documentPreview == nil {
		return false
	}
	current, err := readDocumentPreview(m.liveUI.Document())
	if err != nil {
		m.notice = "cannot approve document: " + err.Error()
		return true
	}
	if current.sha256 == m.documentPreview.sha256 {
		return false
	}
	m.showDocumentPreview(current)
	m.notice = "document changed since the preview; review it and approve again"
	return true
}

// toggleDocumentPreview shows the document below the approval form, selecting
// the approval step so the preview is on screen, or hides it again.
func (m *Model) toggleDocumentPreview() {
	if m.documentPreview != nil {
		m.hideDocumentPreview()
		m.rebuildDetail()
		m.detailOffset = 0
		return
	}
	preview, err := readDocumentPreview(m.liveUI.Document())
	if err != nil {
		m.notice = "cannot preview document: " + err.Error()
		return
	}
	m.showDocumentPreview(preview)
}

// showDocumentPreview puts preview below the approval form and brings it on
// screen, selecting the approval step and scrolling to the preview. Every
// revision the preview reads is shown this way, so an approval is never
// recorded for one the user has not seen.
func (m *Model) showDocumentPreview(preview previewedDocument) {
	m.documentPreview = &preview
	m.followLiveUI()
	m.rebuildDetail()
	m.scrollToDocumentPreview()
}

func (m *Model) hideDocumentPreview() {
	m.documentPreview = nil
}

// addDocumentPreview places the preview after the live form in the selected
// detail, so the form keeps its position at the top.
func (m *Model) addDocumentPreview(doc *detailDocument, node *StepNode) {
	if m.documentPreview == nil || node == nil || node != m.liveUINode() {
		return
	}
	form := slices.IndexFunc(doc.sections, func(s detailSection) bool { return s.label == currentFormLabel })
	if form < 0 {
		return
	}
	text := m.documentPreview.text
	preview := detailSection{label: documentPreviewLabel, kind: detailRailInput, body: text, copy: text}
	doc.sections = slices.Insert(doc.sections, form+1, preview)
}

// scrollToDocumentPreview brings the preview's label to the top of the
// detail pane. The label is searched for only below the form, so form text
// that reads like it cannot divert the scroll.
func (m *Model) scrollToDocumentPreview() {
	lines, _, span := m.liveUIDetail(m.rightPaneWidth())
	if span == nil {
		return
	}
	// span clamps to the form's last line, so this is the form's last
	// screen line.
	_, formEnd := span(math.MaxInt)
	below := min(formEnd+1, len(lines))
	isLabel := func(line string) bool { return tuistyle.Sanitize(line) == "▎ "+documentPreviewLabel }
	if preview := slices.IndexFunc(lines[below:], isLabel); preview >= 0 {
		m.detailOffset = below + preview
		m.clampDetailOffset(m.detailLineCount)
	}
}

// readDocumentPreview reads a document for the inline preview, keeping at
// most the run view's output limits from its start, and hashes the whole
// file as it goes. Memory stays within the preview cap whatever the file's
// size.
func readDocumentPreview(path string) (previewedDocument, error) {
	f, err := os.Open(path) // #nosec G304 -- the workflow's declared document, used as named so it cannot be redirected.
	if err != nil {
		return previewedDocument{}, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	head, err := io.ReadAll(io.LimitReader(io.TeeReader(f, h), maxOutputBytes+1))
	if err != nil {
		return previewedDocument{}, err
	}
	if _, err := io.Copy(h, f); err != nil {
		return previewedDocument{}, err
	}
	text := string(head)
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
	return previewedDocument{text: text, sha256: hex.EncodeToString(h.Sum(nil))}, nil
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
// $EDITOR. The shell reads the variable, as git does, so it may quote a path
// that has spaces and carry arguments such as "code -w".
func documentEditorCommand(path string, getenv func(string) string) (*osexec.Cmd, bool) {
	for _, key := range []string{"VISUAL", "EDITOR"} {
		if editor := strings.TrimSpace(getenv(key)); editor != "" {
			return osexec.Command("sh", "-c", editor+` "$@"`, editor, path), true // #nosec G204 -- runs the user's own $VISUAL/$EDITOR, as git does; the path is a positional argument, never shell text.
		}
	}
	return nil, false
}

// handleDocumentEditorClosed reports an editor failure and brings a shown
// preview back on screen with what the editor left on disk.
func (m *Model) handleDocumentEditorClosed(msg documentEditorClosedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.notice = "editor failed: " + msg.err.Error()
	}
	if m.documentPreview != nil && m.pendingDocumentApproval() {
		preview, err := readDocumentPreview(m.liveUI.Document())
		if err != nil {
			m.notice = "cannot preview document: " + err.Error()
			m.hideDocumentPreview()
			m.rebuildDetail()
		} else {
			m.showDocumentPreview(preview)
		}
	}
	// Restoring the terminal after the editor does not re-enable mouse mode.
	return m, tea.EnableMouseCellMotion
}
