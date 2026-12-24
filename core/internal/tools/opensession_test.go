package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenSessionTool(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	os.Mkdir(filepath.Join(root, "sub"), 0o755)
	os.WriteFile(filepath.Join(root, "file"), nil, 0o644)
	tests := []struct {
		name, args string
		want       OpenSessionArgs
		fail       bool
	}{
		{"defaults", `{"message":" go "}`, OpenSessionArgs{Message: "go", Folder: root}, false},
		{"title and folder", `{"message":"go","title":"a\n b","folder":"` + other + `"}`, OpenSessionArgs{"go", other, "a b"}, false},
		{"relative folder", `{"message":"go","folder":"sub"}`, OpenSessionArgs{Message: "go", Folder: filepath.Join(root, "sub")}, false},
		{"same folder, spelled out", `{"message":"go","folder":"sub/.."}`, OpenSessionArgs{Message: "go", Folder: root}, false},
		{"no message", `{"message":" "}`, OpenSessionArgs{}, true},
		{"no such folder", `{"message":"go","folder":"nope"}`, OpenSessionArgs{}, true},
		{"not a folder", `{"message":"go","folder":"file"}`, OpenSessionArgs{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *OpenSessionArgs
			tool := &OpenSessionTool{Open: func(a OpenSessionArgs) (string, error) { got = &a; return "T", nil }}
			res := tool.Run(context.Background(), root, json.RawMessage(tt.args))
			if res.Error != tt.fail || (got == nil) != tt.fail {
				t.Fatalf("result = %+v, opened = %+v", res, got)
			}
			if got != nil && *got != tt.want {
				t.Fatalf("opened %+v, want %+v", *got, tt.want)
			}
		})
	}
	off := &OpenSessionTool{}
	if !off.Hidden() || !off.Run(context.Background(), root, json.RawMessage(`{"message":"go"}`)).Error {
		t.Fatal("a tool with nowhere to open sessions must be hidden and refuse")
	}
}
