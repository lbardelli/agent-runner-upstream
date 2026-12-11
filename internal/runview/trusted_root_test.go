package runview

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codagent/agent-runner/internal/loader"
)

// linkedWorkflowTree writes files into a checkout directory, links the
// checkout's workflow directory into a workflows root as a namespace, and
// builds the run tree of the linked main-v1.0.yaml.
func linkedWorkflowTree(t *testing.T, files map[string]string) (tree *Tree, checkout string) {
	t.Helper()
	tmp := t.TempDir()
	checkout = filepath.Join(tmp, "checkout", "workflows", "team")
	for name, content := range files {
		path := filepath.Join(checkout, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(tmp, "home", ".agent-runner", "workflows")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(checkout, filepath.Join(root, "team")); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(root, "team", "main-v1.0.yaml")
	wf, err := loader.LoadWorkflow(main, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return BuildTree(&wf, main), checkout
}

func callingWorkflow(name, workflow string) string {
	return "name: " + name + "\ndescription: calls another workflow\nsteps:\n  - id: call\n    workflow: " + workflow + "\n"
}

const leafWorkflow = "name: leaf\ndescription: one step\nsteps:\n  - id: work\n    command: echo hi\n"

func TestEnsureSubWorkflowLoaded_FollowsLinkedWorkflowDirectory(t *testing.T) {
	tree, _ := linkedWorkflowTree(t, map[string]string{
		"main-v1.0.yaml":  callingWorkflow("main", "cycle-v1.0.yaml"),
		"cycle-v1.0.yaml": callingWorkflow("cycle", "leaf-v1.0.yaml"),
		"leaf-v1.0.yaml":  leafWorkflow,
	})

	node := tree.Root.Children[0]
	for _, want := range []string{"call", "work"} {
		if err := tree.EnsureSubWorkflowLoaded(node); err != nil {
			t.Fatalf("EnsureSubWorkflowLoaded() error = %v", err)
		}
		if len(node.Children) != 1 || node.Children[0].ID != want {
			t.Fatalf("children = %v, want one step %q", node.Children, want)
		}
		node = node.Children[0]
	}
}

func TestEnsureSubWorkflowLoaded_RejectsPathsOutsideLinkedDirectory(t *testing.T) {
	tests := map[string]struct {
		workflow string
		link     bool // link the outside file into the linked directory
	}{
		"relative path above the workflows root": {workflow: "../../../../checkout/outside-v1.0.yaml"},
		"symlink out of the linked directory":    {workflow: "leak-v1.0.yaml", link: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tree, checkout := linkedWorkflowTree(t, map[string]string{
				"main-v1.0.yaml":          callingWorkflow("main", tt.workflow),
				"../../outside-v1.0.yaml": leafWorkflow,
			})
			if tt.link {
				outside := filepath.Join(checkout, "..", "..", "outside-v1.0.yaml")
				if err := os.Symlink(outside, filepath.Join(checkout, "leak-v1.0.yaml")); err != nil {
					t.Fatal(err)
				}
			}

			err := tree.EnsureSubWorkflowLoaded(tree.Root.Children[0])

			if err == nil || !strings.Contains(err.Error(), "outside trusted root") {
				t.Fatalf("EnsureSubWorkflowLoaded() error = %v, want outside trusted root", err)
			}
		})
	}
}
