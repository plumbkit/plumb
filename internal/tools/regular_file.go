package tools

// regular_file.go — the one bounded read of a file whose path someone else
// controls: a go.work in a clone, a memory in a directory a user points the audit
// at, a tracked file the audit's name checks read.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// errNotRegular is returned for a path that is not a regular file.
var errNotRegular = errors.New("not a regular file")

// tooLargeError is returned for a file longer than the read limit. A caller that
// counts the files it skipped for size tells it from any other failure with
// errors.As.
type tooLargeError struct{ limit int }

func (e tooLargeError) Error() string { return fmt.Sprintf("larger than %d bytes", e.limit) }

// readRegularFile reads a small regular file whose path a repository or a user
// controls. A file that is really a device, a FIFO or something enormous —
// `go.work -> /dev/zero` committed to a clone, a named pipe called `note.md` —
// must fail fast rather than exhaust memory or block forever:
//
//   - the path must stat as a regular file, following symlinks, before it is opened;
//   - it is opened non-blocking and re-checked on the open descriptor, so a swap
//     between the two checks cannot turn the read into one on a FIFO;
//   - at most limit bytes are read, and a longer file is a tooLargeError.
func readRegularFile(path string, limit int) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: the caller names the path; it is read, never executed
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err = f.Stat(); err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, tooLargeError{limit}
	}
	return data, nil
}
