package session

import "testing"

func TestSearchTitleContentAndLive(t *testing.T) {
	dir := t.TempDir()

	a := New("/p/a")
	a.Title = "need to be able to paste images"
	a.Append(Message{Role: RoleUser, Content: "hello"})
	if err := a.Save(dir); err != nil {
		t.Fatal(err)
	}

	b := New("/p/b")
	b.Title = "unrelated"
	b.Append(Message{Role: RoleAssistant, Content: "You can drop an Image into the composer now."})
	if err := b.Save(dir); err != nil {
		t.Fatal(err)
	}

	// Live session never saved: must still be found.
	c := New("/p/c")
	c.Append(Message{Role: RoleUser, Content: "clipboard image support please"})

	// Tool output should not count as chat content.
	d := New("/p/d")
	d.Append(Message{Role: RoleTool, Content: "image.png"})
	if err := d.Save(dir); err != nil {
		t.Fatal(err)
	}

	hits := Search(dir, "IMAGE", []*Session{c})
	ids := map[string]Hit{}
	for _, h := range hits {
		ids[h.ID] = h
	}
	if len(hits) != 3 {
		t.Fatalf("want 3 hits, got %d: %+v", len(hits), hits)
	}
	if !hits[0].InTitle || hits[0].ID != a.ID {
		t.Fatalf("title match should rank first: %+v", hits[0])
	}
	if h, ok := ids[b.ID]; !ok || h.Snippet == "" {
		t.Fatalf("content match missing snippet: %+v", h)
	}
	if _, ok := ids[c.ID]; !ok {
		t.Fatal("live unsaved session not found")
	}
	if _, ok := ids[d.ID]; ok {
		t.Fatal("tool output should not match")
	}
	if len(Search(dir, "  ", nil)) != 0 {
		t.Fatal("blank query should return nothing")
	}
}
