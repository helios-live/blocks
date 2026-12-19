package tools

import (
	"io"
	"os"
)

// LocJobTail returns the last n bytes of a js background job's log file.
func LocJobTail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	cut := false
	if st.Size() > n {
		f.Seek(st.Size()-n, io.SeekStart)
		cut = true
	}
	b, _ := io.ReadAll(f)
	if cut {
		return "…" + string(b)
	}
	return string(b)
}
