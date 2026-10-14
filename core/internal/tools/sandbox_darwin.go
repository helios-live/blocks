//go:build darwin

package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// platformShellSandbox confines a shell command with Seatbelt (sandbox-exec).
//
// The profile allows reads and execution anywhere — a build genuinely needs to
// read /usr, /System and the toolchain — but denies every filesystem write
// except inside the project root and the system temp directories. That is the
// containment that matters for bash: the model cannot rewrite a dotfile, a
// launch agent, or another project through the shell.
//
// sandbox-exec is formally deprecated by Apple but remains present and working
// on every shipping macOS; it is the only OS-level confinement available
// without shipping a separate binary.
func platformShellSandbox(root string) ([]string, bool) {
	profile := seatbeltProfile(root)
	return []string{"/usr/bin/sandbox-exec", "-p", profile}, true
}

// seatbeltProfile renders the SBPL profile for the given project root.
func seatbeltProfile(root string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	// Everything is writable by default; cut that back to the project root and
	// temp dirs so the deny below is the exception rather than the rule.
	b.WriteString("(deny file-write*)\n")
	for _, p := range writeAllowlist(root) {
		fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", p)
	}
	return b.String()
}

// writeAllowlist is the set of paths a confined command may write to: the
// project root plus the temp locations the OS and common tools expect.
func writeAllowlist(root string) []string {
	paths := []string{canonical(root)}
	for _, p := range []string{
		os.TempDir(),
		"/tmp",
		"/private/tmp",
		"/private/var/folders",
		"/dev",
	} {
		if p != "" {
			paths = append(paths, canonical(p))
		}
	}
	return dedupe(paths)
}

// canonical resolves symlinks on the deepest existing ancestor so that /tmp and
// /private/tmp are compared as the same directory.
func canonical(p string) string {
	if p == "" {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	resolved, err := resolveExisting(abs)
	if err != nil {
		return abs
	}
	return resolved
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, p := range in {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
