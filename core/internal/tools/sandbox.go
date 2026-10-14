package tools

import "context"

// shellSandbox returns the argv prefix that confines a shell command to root,
// or ok=false when the platform cannot confine it (in which case the command
// runs unconfined, exactly as it did before the sandbox existed).
//
// The returned prefix is prepended to the shell invocation, so a call becomes
//
//	<prefix...> /bin/sh -c "<command>"
//
// so the shell and everything it forks inherit the confinement. This is what
// makes "jailed to the project dir" real for bash: the app-level ResolvePath
// checks only ever see the tools' own path arguments, never an absolute path
// typed inside a shell command.
func shellSandbox(root string) (prefix []string, ok bool) {
	if root == "" {
		return nil, false
	}
	return platformShellSandbox(root)
}

// sandboxShell reports whether a command should run confined, and the argv
// prefix to do it. A context carrying the exec grant runs unconfined, which is
// how an approved "this command needs the wider machine" call escapes the jail.
func sandboxShell(ctx context.Context, root string) (prefix []string, ok bool) {
	if AccessFrom(ctx).Has(AccessExec) {
		return nil, false
	}
	return shellSandbox(root)
}
