package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
)

// Bound the scan independently of the selected bytes. One scan can
// reach the end of a maximum-size platform upload.
const MaxRangeScanBytes = 500 << 20

var ErrRangeScanLimit = errors.New("line range exceeds the file scan limit")

// ErrRangeUnsupported identifies an image that fails the range pipeline
// on fixed input. A transport failure does not establish that condition.
var ErrRangeUnsupported = errors.New("sandbox image does not support range reads")

// LineRange selects one-based, inclusive lines, including their original
// terminators. A nonpositive End reads through EOF.
type LineRange struct {
	Start, End int64
}

// Bounds avoids subtracting from a negative start or overflowing an
// inclusive end. One more line than any bounded scan can contain means EOF.
func (r LineRange) Bounds() (first, count int64) {
	first = max(1, r.Start)
	if r.End <= 0 {
		return first, MaxRangeScanBytes + 1
	}
	return first, max(0, r.End-first+1)
}

func (r LineRange) Read(ctx context.Context, src io.Reader) ([]byte, error) {
	return r.read(ctx, src, MaxRangeScanBytes, MaxFileBytes)
}

func (r LineRange) read(ctx context.Context, src io.Reader, scanLimit int64, outputLimit int) ([]byte, error) {
	first, count := r.Bounds()
	if count == 0 {
		return nil, nil
	}
	// Discard skipped lines in chunks. Neither a long prefix nor one
	// unbroken line can force a buffer the size of the source file.
	in := bufio.NewReaderSize(io.LimitReader(src, scanLimit+1), 32<<10)
	var data []byte
	var scanned int64
	line := int64(1)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A byte can end at most one line. If even all newlines
		// could not reach any selected bytes, skip this buffer at once.
		if n := in.Buffered(); n > 0 && int64(n) <= first-line && int64(n) <= scanLimit-scanned {
			block, _ := in.Peek(n)
			line += int64(bytes.Count(block, []byte{'\n'}))
			_, _ = in.Discard(n)
			scanned += int64(n)
			continue
		}
		chunk, err := in.ReadSlice('\n')
		scanned += int64(len(chunk))
		if scanned > scanLimit {
			// LimitReader allows one byte beyond the scan. Check the
			// selection within the limit first, just as the pod does.
			chunk = chunk[:len(chunk)-1]
			err = ErrRangeScanLimit
		}
		if line >= first {
			if len(chunk) > outputLimit-len(data) {
				return nil, ErrFileTooLarge
			}
			data = append(data, chunk...)
		}
		switch err {
		case io.EOF:
			return data, nil
		case bufio.ErrBufferFull:
			continue
		case nil:
			if line >= first {
				count--
				if count == 0 {
					return data, nil
				}
			}
			line++
		default:
			return nil, err
		}
	}
}
