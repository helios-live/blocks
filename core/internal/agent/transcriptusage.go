package agent

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
)

// transcriptContext is the prompt size of the last API call in Claude Code's
// saved transcript of session sid (input + cache read + cache write), 0 when
// there is none. It keeps the measured count across blocks restarts.
func transcriptContext(sid string) int {
	if sid == "" {
		return 0
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return 0
	}
	m, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", sid+".jsonl"))
	if len(m) == 0 {
		return 0
	}
	f, err := os.Open(m[0])
	if err != nil {
		return 0
	}
	defer f.Close()
	// The last call is near the end; long transcripts are only read from
	// their last 8 MB.
	if fi, err := f.Stat(); err == nil && fi.Size() > 8<<20 {
		f.Seek(fi.Size()-8<<20, io.SeekStart)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	last := 0
	for sc.Scan() {
		var l struct {
			Type      string `json:"type"`
			Sidechain bool   `json:"isSidechain"`
			Message   struct {
				Usage *struct {
					In         int `json:"input_tokens"`
					CacheRead  int `json:"cache_read_input_tokens"`
					CacheWrite int `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &l) != nil || l.Type != "assistant" || l.Sidechain || l.Message.Usage == nil {
			continue
		}
		if n := l.Message.Usage.In + l.Message.Usage.CacheRead + l.Message.Usage.CacheWrite; n > 0 {
			last = n
		}
	}
	return last
}
