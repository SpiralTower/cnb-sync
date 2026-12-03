package cnb_sync_test

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCNBWorkflowHasRequiredPipelines(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../.cnb.yml")
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatalf("parse .cnb.yml: %v", err)
	}
	fallback, ok := root["$"].(map[string]any)
	if !ok {
		t.Fatal(".cnb.yml has no $ fallback configuration")
	}
	if _, ok := fallback["vscode"]; !ok {
		t.Fatal(".cnb.yml no longer preserves the development environment")
	}
	for _, event := range []string{"push", "tag_push"} {
		if _, ok := fallback[event]; !ok {
			t.Fatalf(".cnb.yml has no %s pipeline", event)
		}
	}
}
