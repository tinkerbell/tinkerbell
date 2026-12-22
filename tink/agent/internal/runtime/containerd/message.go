package containerd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"unicode/utf8"
)

const (
	messagePath     = "/tink-agent-message"
	maxMessageBytes = 4 * 1024
)

// newMessageFile creates a private bind source for one Action attempt.
// The caller must run cleanup even when retaining a failed container.
func newMessageFile() (*os.File, func() error, error) {
	dir, err := os.MkdirTemp("", "tink-message-")
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Create(filepath.Join(dir, "message"))
	if err != nil {
		_ = os.Remove(dir)
		return nil, nil, err
	}
	cleanup := func() error {
		return errors.Join(f.Close(), os.RemoveAll(dir))
	}
	// The image may run as any UID. The parent directory (0700) restricts host access.
	if err := f.Chmod(0o666); err != nil { // #nosec G302 -- Action UIDs need write access to this bind-mounted inode.
		_ = cleanup()
		return nil, nil, err
	}
	return f, cleanup, nil
}

// lastMessage returns up to 4 KiB from the beginning of the final line.
func lastMessage(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}

	// Search backwards in fixed-size blocks so earlier lines can be skipped.
	var buf [maxMessageBytes]byte
	var start int64
	end := info.Size()
	for pos := end; pos > 0; {
		offset := max(pos-maxMessageBytes, 0)
		block := buf[:pos-offset]
		if _, err := f.ReadAt(block, offset); err != nil {
			return "", err
		}
		if pos == info.Size() {
			block = bytes.TrimSuffix(bytes.TrimSuffix(block, []byte("\n")), []byte("\r"))
			end = offset + int64(len(block))
		}
		if i := bytes.LastIndexByte(block, '\n'); i >= 0 {
			start = offset + int64(i) + 1
			break
		}
		pos = offset
	}

	line := buf[:min(end-start, maxMessageBytes)]
	if _, err := f.ReadAt(line, start); err != nil {
		return "", err
	}
	if end-start > maxMessageBytes {
		// Drop only a partial rune at the cutoff. Malformed UTF-8 is still an error.
		i := len(line) - 1
		for i > 0 && !utf8.RuneStart(line[i]) {
			i--
		}
		if !utf8.FullRune(line[i:]) {
			line = line[:i]
		}
	}
	if !utf8.Valid(line) {
		return "", errors.New("action message must be valid UTF-8")
	}
	return string(line), nil
}
