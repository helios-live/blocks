package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// claudeFile finds Claude Code's saved transcript of conversation sid.
func claudeFile(sid string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	m, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", sid+".jsonl"))
	if sid == "" || len(m) == 0 {
		return "", fmt.Errorf("no transcript for %q", sid)
	}
	return m[0], nil
}

// editClaude replaces the tool results in texts (by call id) in Claude Code's
// own copy of conversation sid. Claude Code must not be running it. Nothing is written unless every result was found.
func editClaude(sid string, texts map[string]string) error {
	path, err := claudeFile(sid)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	found := map[string]bool{}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		var l map[string]any
		if dec.Decode(&l) != nil {
			continue // cut off mid-write
		}
		changed := false
		msg, _ := l["message"].(map[string]any)
		blocks, _ := msg["content"].([]any)
		for _, x := range blocks {
			b, _ := x.(map[string]any)
			switch {
			case l["type"] == "user" && b["type"] == "tool_result":
				id, _ := b["tool_use_id"].(string)
				text, ok := texts[id]
				if !ok {
					continue
				}
				b["content"] = textBlocks(text)
				l["toolUseResult"] = textBlocks(text)
				found[id], changed = true, true
			case l["type"] == "assistant" && b["type"] == "tool_use":
				id, _ := b["id"].(string)
				if _, ok := texts[id]; !ok {
					continue
				}
				// As session.applyPruned does for the other providers.
				if in, _ := json.Marshal(b["input"]); len(in) > 200 {
					short := map[string]any{"pruned": "see the result"}
					b["input"] = short
					if w, ok := l["wireToolInputs"].(map[string]any); ok {
						w[id] = short
					}
					changed = true
				}
			}
		}
		if !changed {
			out.Write(line)
			out.WriteByte('\n')
		} else if err := enc.Encode(l); err != nil {
			return err
		}
	}
	if len(found) != len(texts) {
		return fmt.Errorf("%d of %d results are in the conversation", len(found), len(texts))
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), sid+".*.tmp") // created 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(out.Bytes())
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func textBlocks(s string) []any { return []any{map[string]any{"type": "text", "text": s}} }
