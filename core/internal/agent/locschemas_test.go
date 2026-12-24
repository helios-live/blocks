package agent

import (
	"testing"

	"github.com/helios-live/blocks/core/internal/tools"
)

// On loc the model has only js, so open_session has to be listed next to it.
func TestLocOffersOpenSession(t *testing.T) {
	open := &tools.OpenSessionTool{Open: func(tools.OpenSessionArgs) (string, error) { return "", nil }}
	for _, tt := range []struct {
		name string
		tool *tools.OpenSessionTool
		want int
	}{{"a chat", open, 2}, {"no app", &tools.OpenSessionTool{}, 1}, {"a subagent", nil, 1}} {
		a := &Agent{Tools: tools.NewRegistry()}
		if tt.tool != nil {
			a.Tools.Add(tt.tool)
		}
		if got := a.locSchemas(tools.JSTool{}); len(got) != tt.want {
			t.Errorf("%s: %d tools, want %d", tt.name, len(got), tt.want)
		}
	}
}
