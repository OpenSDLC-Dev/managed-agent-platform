package toolset_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// Reconstruct the boundaries in the Cloud read recording (wire-recordings #78).
// Non-ASCII cases pin the inferred unit, a Unicode code point.
func TestReadCloudLimits(t *testing.T) {
	line := func(n int) string {
		prefix := fmt.Sprintf("REC77-L%06d|", n)
		return prefix + strings.Repeat(" ", 1024-len(prefix)-5) + "|END\n"
	}
	var src strings.Builder
	for n := 1; n <= 5120; n++ {
		src.WriteString(line(n))
	}
	numbered := func(lo, hi int) string {
		var b strings.Builder
		for i := lo; i <= hi; i++ {
			fmt.Fprintf(&b, "%d\t%s", i, line(i))
		}
		return b.String()
	}
	check := func(t *testing.T, data, lines string, fault error, isErr bool, want string) {
		t.Helper()
		sb := &fakeSandbox{files: map[string]string{"/source": data}, readErr: fault}
		input := `{"file_path":"/source"`
		if lines != "" {
			input += `,"view_range":` + lines
		}
		res, err := run(t, sb, "read", input+"}")
		path := "/source"
		if isErr {
			path = ""
		}
		if err != nil || res.IsError != isErr || res.Content != want || res.ReadPath != path || len(sb.writes) > 0 {
			t.Errorf("range=%s err=%v is_error=%t path=%q writes=%v got %d bytes %.85q, want is_error=%t %d bytes %.85q", lines, err, res.IsError, res.ReadPath, sb.writes, len(res.Content), res.Content, isErr, len(want), want)
		}
	}
	t.Run("whole file over four MiB", func(t *testing.T) {
		check(t, "", "", sandbox.ErrFileTooLarge, true, "File content (at least 4194304 bytes) exceeds the 110000 character limit. Use the view_range parameter to read specific line ranges, e.g. view_range: [1, 500].")
	})
	t.Run("inclusive lines in a five MiB file", func(t *testing.T) {
		check(t, src.String(), "[100,102]", nil, false, numbered(100, 102))
		check(t, src.String(), "[1,107]", nil, false, numbered(1, 107))
		check(t, src.String(), "[1,108]", nil, true, "The requested range produced 110916 characters (109 lines), exceeding the 110000 character limit. Narrow the view_range to read a smaller portion.")
	})
	for _, ch := range []string{"A", "读", "🌙"} {
		t.Run(ch, func(t *testing.T) {
			full := strings.Repeat(ch, 109997)
			check(t, full, "", nil, false, "1\t"+full+"\n")
			check(t, full+"\n", "[1,1]", nil, false, "1\t"+full+"\n")
			for _, n := range []int{109998, 110000, 110001} {
				check(t, strings.Repeat(ch, n), "", nil, true, fmt.Sprintf("File content (%d characters on 2 line(s)) exceeds the 110000 character limit. The file has very long lines that cannot be split with view_range. The read tool cannot return part of a line, so it cannot show these lines; do not retry reading them with it.", n+3))
			}
		})
	}
	t.Run("count the text that can be persisted", func(t *testing.T) {
		// Two code points per decomposed accent. A stripped NUL must not
		// push an otherwise valid result over the formatted limit.
		line := strings.Repeat("e\u0301", 54998) + "🌙"
		check(t, line+"\x00", "[1,1]", nil, false, "1\t"+line+"\n")
		check(t, line+"\x00a", "[1,1]", nil, true, "The requested range produced 110001 characters (2 lines), exceeding the 110000 character limit. Narrow the view_range to read a smaller portion.")
	})
	t.Run("range label contributes to the limit", func(t *testing.T) {
		prefix := strings.Repeat("\n", 999)
		line := strings.Repeat("读", 109994)
		check(t, prefix+line, "[1000,1000]", nil, false, "1000\t"+line+"\n")
		check(t, prefix+line+"🌙", "[1000,1000]", nil, true, "The requested range produced 110001 characters (2 lines), exceeding the 110000 character limit. Narrow the view_range to read a smaller portion.")
	})
	t.Run("line endings and numbering", func(t *testing.T) {
		check(t, "a\n\nb\r\nlast", "", nil, false, "1\ta\n2\t\n3\tb\r\n4\tlast\n")
		check(t, "a\n\nb\r\nlast", "[2,-1]", nil, false, "2\t\n3\tb\r\n4\tlast\n")
		check(t, "end\n", "[2,3]", nil, false, "")
		check(t, "", "", nil, false, "")
	})
}

func TestReadRangeRefusals(t *testing.T) {
	for _, tc := range []struct {
		fault error
		want  string
	}{
		{sandbox.ErrFileTooLarge, "Narrow the view_range"},
		{sandbox.ErrRangeScanLimit, "scan limit"},
		{sandbox.ErrRangeUnsupported, "dd iflag=fullblock"},
		{sandbox.ErrFileNotExist, "no such file"},
		{sandbox.ErrNotRegularFile, "not a regular file"},
	} {
		res, err := run(t, &fakeSandbox{readErr: tc.fault}, "read", `{"file_path":"x","view_range":[1,2]}`)
		if err != nil || !res.IsError || res.ReadPath != "" || !strings.Contains(res.Content, tc.want) {
			t.Errorf("%v: %+v, %v", tc.fault, res, err)
		}
	}
	transport := errors.New("range transport failed")
	if _, err := run(t, &fakeSandbox{readErr: transport}, "read", `{"file_path":"x","view_range":[1,2]}`); !errors.Is(err, transport) {
		t.Fatalf("transport failure returned %v", err)
	}
	// A multi-line whole-file refusal should still suggest a range.
	res, err := run(t, &fakeSandbox{files: map[string]string{"/page": strings.Repeat("row\n", 20000)}}, "read", `{"file_path":"/page"}`)
	if err != nil || !res.IsError || res.ReadPath != "" || !strings.Contains(res.Content, "Use the view_range") {
		t.Fatalf("short lines: %.140q, %v", res.Content, err)
	}
	edit, err := run(t, &fakeSandbox{readErr: sandbox.ErrFileTooLarge}, "edit", `{"file_path":"x","old_string":"a","new_string":"b"}`)
	if err != nil || !edit.IsError || !strings.Contains(edit.Content, "4194304") || strings.Contains(edit.Content, "view_range") {
		t.Fatalf("edit: %+v, %v", edit, err)
	}
}
