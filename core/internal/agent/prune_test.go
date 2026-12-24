package agent

import (
	"testing"

	"github.com/helios-live/blocks/core/internal/session"
)

func TestParsePruned(t *testing.T) {
	for _, c := range []struct {
		name, in string
		want     int
		err      bool
	}{
		{"plain", `{"prune":[{"id":3,"note":"x"}]}`, 1, false},
		{"fenced", "Sure:\n```json\n{\"prune\":[{\"id\":3,\"note\":\"x\"}]}\n```", 1, false},
		{"empty", `{"prune":[]}`, 0, false},
		{"prose", "nothing to do", 0, true},
		{"broken", `{"prune":[{"id":}]}`, 0, true},
	} {
		got, err := parsePruned(c.in)
		if (err != nil) != c.err || len(got) != c.want {
			t.Errorf("%s: got %v, %v", c.name, got, err)
		}
	}
}

func TestReplayImages(t *testing.T) {
	msgs := make([]session.Message, 0, replayImages+1)
	for range replayImages + 1 {
		msgs = append(msgs, session.Message{Role: session.RoleUser, Content: "see", Images: []session.Image{{MediaType: "image/png", Data: "AA"}}})
	}
	if _, images := replay(msgs); len(images) != replayImages {
		t.Errorf("%d images, want %d", len(images), replayImages)
	}
	if s, _ := replay(nil); s != "" {
		t.Errorf("empty replay = %q", s)
	}
}
