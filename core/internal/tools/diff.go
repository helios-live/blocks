package tools

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// DiffLine is one line of a unified diff: Kind is " " (context), "-" (removed),
// "+" (added) or "@" (hunk header).
type DiffLine struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// EditArgs is the edit tool's argument shape, shared by the tool and the
// approval preview so both agree on what the edit will do.
type EditArgs struct {
	Path       string `json:"path"`
	Old        string `json:"old_string"`
	New        string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

// ApplyEdit replaces old_string with new_string in content, returning the new
// content and the number of replacements. It errors on a missing or ambiguous
// match, mirroring the edit tool's contract.
func ApplyEdit(content string, a EditArgs) (string, int, error) {
	if a.Old == "" {
		return "", 0, fmt.Errorf("old_string must not be empty")
	}
	count := strings.Count(content, a.Old)
	if count == 0 {
		return "", 0, fmt.Errorf("old_string not found in %s", a.Path)
	}
	if count > 1 && !a.ReplaceAll {
		return "", 0, fmt.Errorf("old_string appears %d times; add more context or set replace_all", count)
	}
	if a.ReplaceAll {
		return strings.ReplaceAll(content, a.Old, a.New), count, nil
	}
	return strings.Replace(content, a.Old, a.New, 1), count, nil
}

// PreviewEdit reads the file at abs and returns the diff the edit would
// produce. It is read-only: nothing is written. When the file cannot be read
// or the edit cannot apply, it returns the diff of old_string -> new_string so
// the approver still sees exactly what is being proposed.
func PreviewEdit(abs string, a EditArgs) ([]DiffLine, error) {
	data, err := os.ReadFile(abs)
	if err != nil {
		return stringDiff(a.Old, a.New), nil
	}
	out, _, err := ApplyEdit(string(data), a)
	if err != nil {
		return stringDiff(a.Old, a.New), nil
	}
	return lineDiff(string(data), out), nil
}

// stringDiff renders a before/after pair as a plain patch.
func stringDiff(old, new string) []DiffLine {
	ol, nl := splitLines(old), splitLines(new)
	out := []DiffLine{{Kind: "@", Text: fmt.Sprintf("@@ -%s +%s @@", span(1, len(ol)), span(1, len(nl)))}}
	for _, l := range ol {
		out = append(out, DiffLine{Kind: "-", Text: l})
	}
	for _, l := range nl {
		out = append(out, DiffLine{Kind: "+", Text: l})
	}
	return out
}

// diffContext is the number of unchanged lines kept around each change, as in a
// unified diff.
const diffContext = 3

// diffOp is one line of the raw diff with its old/new positions.
type diffOp struct {
	kind  string
	text  string
	oldNo int
	newNo int
}

// lineDiff computes a unified diff between a and b: only the changed lines plus
// three lines of context, grouped into @@ hunks, so a one-line edit shows a
// small patch rather than the whole file. No external dependency, no color:
// the UI colors it.
func lineDiff(a, b string) []DiffLine {
	return hunks(lcsOps(splitLines(a), splitLines(b)))
}

// lcsOps diffs two line slices via a longest common subsequence, tracking each
// line's 1-based old and new position.
func lcsOps(al, bl []string) []diffOp {
	n, m := len(al), len(bl)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if al[i] == bl[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var out []diffOp
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case al[i] == bl[j]:
			out = append(out, diffOp{" ", al[i], i + 1, j + 1})
			i, j = i+1, j+1
		case dp[i+1][j] >= dp[i][j+1]:
			out = append(out, diffOp{"-", al[i], i + 1, j + 1})
			i++
		default:
			out = append(out, diffOp{"+", bl[j], i + 1, j + 1})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, diffOp{"-", al[i], i + 1, j + 1})
	}
	for ; j < m; j++ {
		out = append(out, diffOp{"+", bl[j], i + 1, j + 1})
	}
	return out
}

// hunks groups the raw diff into @@ hunks, keeping diffContext unchanged lines
// around each change and merging changes whose context would overlap.
func hunks(ops []diffOp) []DiffLine {
	var changes []int
	for i, o := range ops {
		if o.kind != " " {
			changes = append(changes, i)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	var out []DiffLine
	emit := func(first, last int) {
		lo := first - diffContext
		if lo < 0 {
			lo = 0
		}
		hi := last + diffContext
		if hi > len(ops)-1 {
			hi = len(ops) - 1
		}
		seg := ops[lo : hi+1]
		oldStart, newStart := seg[0].oldNo, seg[0].newNo
		for _, o := range seg {
			if o.kind != "+" {
				oldStart = o.oldNo
				break
			}
		}
		for _, o := range seg {
			if o.kind != "-" {
				newStart = o.newNo
				break
			}
		}
		oldCount, newCount := 0, 0
		for _, o := range seg {
			if o.kind != "+" {
				oldCount++
			}
			if o.kind != "-" {
				newCount++
			}
		}
		out = append(out, DiffLine{Kind: "@", Text: fmt.Sprintf("@@ -%s +%s @@", span(oldStart, oldCount), span(newStart, newCount))})
		for _, o := range seg {
			out = append(out, DiffLine{Kind: o.kind, Text: o.text})
		}
	}
	start, end := changes[0], changes[0]
	for _, c := range changes[1:] {
		// Split when more than 2*diffContext unchanged lines separate changes,
		// so their context does not touch (matching git's hunk merging).
		if c-end > 2*diffContext+1 {
			emit(start, end)
			start = c
		}
		end = c
	}
	emit(start, end)
	return out
}

// span renders a hunk range the way git does: "0,0" for an empty side, a bare
// number for a single line, otherwise "start,count".
func span(start, count int) string {
	switch count {
	case 0:
		return "0,0"
	case 1:
		return strconv.Itoa(start)
	default:
		return fmt.Sprintf("%d,%d", start, count)
	}
}

// splitLines splits on newlines, dropping the trailing empty element so a file
// ending in "\n" does not produce a phantom blank line.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
