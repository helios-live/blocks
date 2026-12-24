package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// OpenSessionName is the tool's name; the governor has its own rule for it.
const OpenSessionName = "open_session"

// OpenSessionArgs is one open_session call. Once parsed, Folder is absolute.
type OpenSessionArgs struct {
	Message string `json:"message"`
	Folder  string `json:"folder"`
	Title   string `json:"title"`
}

// ParseOpenSession decodes a call made from a session in root, which is the
// folder it falls back to.
func ParseOpenSession(root string, args json.RawMessage) (OpenSessionArgs, error) {
	var a OpenSessionArgs
	if err := decode(args, &a); err != nil {
		return a, err
	}
	a.Message = strings.TrimSpace(a.Message)
	a.Title = strings.Join(strings.Fields(a.Title), " ")
	if a.Message == "" {
		return a, errors.New("message is required")
	}
	f := strings.TrimSpace(a.Folder)
	if f == "" {
		a.Folder = root
		return a, nil
	}
	if f == "~" || strings.HasPrefix(f, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return a, err
		}
		f = filepath.Join(home, f[1:])
	}
	f, err := ResolvePathLoose(root, f)
	if err != nil {
		return a, err
	}
	// Another spelling of the current folder is still the current folder.
	if fi, err := os.Stat(f); err == nil && root != "" {
		if ri, err := os.Stat(root); err == nil && os.SameFile(fi, ri) {
			f = root
		}
	}
	a.Folder = f
	return a, nil
}

// OpenSessionTool opens another session in the app and sends it its first
// message. Subagents don't get it.
type OpenSessionTool struct {
	// Open creates the session, starts it and returns its title. Nil where
	// there is no app to show it in: the tool is then not offered.
	Open func(OpenSessionArgs) (title string, err error)
}

func (*OpenSessionTool) Name() string { return OpenSessionName }
func (*OpenSessionTool) Description() string {
	return "Open a new session in the app's sidebar and send it its first message. It starts working right away, on its own, with this session's permission mode, provider and model; the user stays in this chat and you do not get its answer. The new session sees nothing of this conversation, so the message must hold everything it needs. Use it when the user asks for a new session (or chat, or tab). For work whose result you need here, do it yourself."
}
func (*OpenSessionTool) Schema() json.RawMessage {
	return mustSchema(`{
		"type":"object",
		"properties":{
			"message":{"type":"string","description":"The first message, complete on its own."},
			"folder":{"type":"string","description":"Project folder to open it in. Leave out for this session's folder; give another only if the user named it."},
			"title":{"type":"string","description":"Short title for the sidebar. Left out, it comes from the message."}
		},
		"required":["message"]
	}`)
}

// Hidden keeps the tool out of the model's list where it can't work.
func (t *OpenSessionTool) Hidden() bool { return t.Open == nil }

func (t *OpenSessionTool) Run(ctx context.Context, root string, args json.RawMessage) Result {
	fail := func(err error) Result { return Result{Output: "session not opened: " + err.Error(), Error: true} }
	if t.Open == nil {
		return fail(errors.New("not available here"))
	}
	a, err := ParseOpenSession(root, args)
	if err != nil {
		return fail(err)
	}
	if info, err := os.Stat(a.Folder); err != nil {
		return fail(err)
	} else if !info.IsDir() {
		return fail(fmt.Errorf("%s is not a folder", a.Folder))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	title, err := t.Open(a)
	if err != nil {
		return fail(err)
	}
	return Result{Output: fmt.Sprintf("Opened session %q in %s. It is working on the message now.", title, a.Folder)}
}
