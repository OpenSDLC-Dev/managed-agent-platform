package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"testing/iotest"
)

func TestLineRangeBudgets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lines  LineRange
		scan   int64
		output int
		want   string
		err    error
	}{
		{"ends at scan cap", LineRange{2, 2}, 5, 3, "bb\n", nil},
		{"incomplete scan", LineRange{2, 2}, 4, 3, "", ErrRangeScanLimit},
		{"selection overflows before scan cap", LineRange{2, 2}, 4, 1, "", ErrFileTooLarge},
		{"sentinel does not count toward selection", LineRange{2, 2}, 4, 2, "", ErrRangeScanLimit},
		{"cap before start", LineRange{3, 3}, 5, 1, "", ErrRangeScanLimit},
		{"cap at EOF", LineRange{3, -1}, 6, 1, "c", nil},
		{"oversized selection", LineRange{2, 0}, 6, 3, "", ErrFileTooLarge},
		{"no final newline", LineRange{3, 3}, 7, 1, "c", nil},
		{"inverted", LineRange{3, 1}, 0, 0, "", nil},
		{"negative start", LineRange{math.MinInt64, 1}, 2, 2, "a\n", nil},
		{"beyond EOF", LineRange{math.MaxInt64, math.MaxInt64}, 6, 1, "", nil},
		{"large end", LineRange{1, math.MaxInt64}, 6, 6, "a\nbb\nc", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.lines.read(t.Context(), iotest.OneByteReader(strings.NewReader("a\nbb\nc")), tc.scan, tc.output)
			if !errors.Is(err, tc.err) || string(got) != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (LineRange{}).Read(ctx, strings.NewReader("a")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	fault := io.ErrUnexpectedEOF
	src := io.MultiReader(strings.NewReader("a\nb"), iotest.ErrReader(fault))
	if got, err := (LineRange{}).Read(t.Context(), src); !errors.Is(err, fault) || len(got) != 0 {
		t.Fatalf("short read: %q, %v", got, err)
	}
	// An early selection must not consume the entire archive entry.
	in := bytes.NewBufferString("first\n" + strings.Repeat("x", 1<<20))
	if got, err := (LineRange{1, 1}).Read(t.Context(), in); err != nil || string(got) != "first\n" || in.Len() < 900000 {
		t.Fatalf("read %q, %v, %d left", got, err, in.Len())
	}
}

// Crossing a buffer can split the skipped line. A prefix of empty lines
// exercises the case where every byte advances the line number.
func TestLineRangeSkipsDensePrefix(t *testing.T) {
	const skipped = 70000
	for _, line := range []string{"\n", "ab\n"} {
		prefix := strings.Repeat(line, skipped)
		src := prefix + "target\nlater\n"
		lines := LineRange{skipped + 1, skipped + 1}
		end := int64(len(prefix) + len("target\n"))
		got, err := lines.read(t.Context(), strings.NewReader(src), end, 7)
		if err != nil || string(got) != "target\n" {
			t.Fatalf("line %q: %q, %v", line, got, err)
		}
		for _, limit := range []int64{(1 << 16) - 1, end - 1} {
			if got, err := lines.read(t.Context(), strings.NewReader(src), limit, 7); !errors.Is(err, ErrRangeScanLimit) || len(got) != 0 {
				t.Fatalf("line %q limit %d: %q, %v", line, limit, got, err)
			}
		}
	}
}
