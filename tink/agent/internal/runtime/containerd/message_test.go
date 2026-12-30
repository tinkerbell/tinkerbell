package containerd

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/go-logr/logr"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/tinkerbell/tinkerbell/tink/agent/internal/spec"
)

func TestLastMessage(t *testing.T) {
	const limit = 4 * 1024
	prefix := "start:" + strings.Repeat("x", limit-len("start:"))
	for _, tc := range []struct {
		name     string
		contents string
		want     string
	}{
		{"empty file", "", ""},
		{"unterminated single character", "x", "x"},
		{"exact limit", "earlier\n" + prefix + "\n", prefix},
		{"CRLF across limit", prefix[:limit-1] + "\r\n", prefix[:limit-1]},
		{"oversized unterminated line", prefix + "x", prefix},
		{"oversized final line", "earlier\n" + prefix + strings.Repeat("y", 3*limit) + "\r\n", prefix},
		{"oversized earlier line", prefix + "x\nfinal\n", "final"},
		{"CR inside line", prefix[:limit-1] + "\rmore", prefix[:limit-1] + "\r"},
		{"single newline", "\n", ""},
		{"empty final line", "earlier\n\n", ""},
		{"empty final CRLF line", "earlier\r\n\r\n", ""},
		{"unterminated", "earlier\n  final\t", "  final\t"},
		{"CRLF", "earlier\r\n { msg: \"disk is full\" } \r\n", " { msg: \"disk is full\" } "},
		{"UTF-8 ends at limit", prefix[:limit-3] + "界more", prefix[:limit-3] + "界"},
		{"UTF-8 crosses limit", "earlier\n" + prefix[:limit-2] + "界more\n", prefix[:limit-2]},
		{"invalid earlier line", "\xff\nok", "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readTestMessage(t, tc.contents)
			if err != nil || got != tc.want {
				t.Errorf("lastMessage returned %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if got, err := readTestMessage(t, "ok\n\xff"); err == nil || got != "" {
		t.Errorf("invalid UTF-8 returned %q, %v", got, err)
	}
}

func newTestMessageFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "message-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

func readTestMessage(t *testing.T, contents string) (string, error) {
	t.Helper()
	f := newTestMessageFile(t)
	if _, err := f.WriteString(contents); err != nil {
		t.Fatal(err)
	}
	return lastMessage(f)
}

func TestMessageFileLifecycle(t *testing.T) {
	var previousDir string
	for range 2 {
		f, cleanup, err := newMessageFile()
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(f.Name())
		t.Cleanup(func() {
			if err := cleanup(); err != nil {
				t.Error(err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("message directory survived attempt cleanup: %v", err)
			}
		})
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if dir == previousDir || dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("expected a fresh private directory, got %s (%v)", dir, dirInfo)
		}
		previousDir = dir
		info, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != 0 || info.Mode() != 0o666 {
			t.Fatalf("expected a fresh writable regular file, got %s (%v)", f.Name(), info)
		}
		// A writer in the container gets a separate file description for the same inode.
		if err := os.WriteFile(f.Name(), []byte("earlier\nresult\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := lastMessage(f); err != nil || got != "result" {
			t.Fatalf("lastMessage returned %q, %v", got, err)
		}
	}

	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if f, _, err := newMessageFile(); err == nil || f != nil {
		t.Errorf("expected file creation to fail, got %v, %v", f, err)
	}
}

func TestActionMessageMount(t *testing.T) {
	source := t.TempDir()
	volumes := []spec.Volume{spec.Volume(source + ":/data:ro")}
	for _, tc := range []struct {
		name       string
		file       *os.File
		wantMounts int
	}{
		{"without message file", nil, 1},
		{"with message file", newTestMessageFile(t), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var config oci.Spec
			for _, opt := range actionMounts(logr.Discard(), volumes, tc.file) {
				if err := opt(t.Context(), nil, nil, &config); err != nil {
					t.Fatal(err)
				}
			}
			if len(config.Mounts) != tc.wantMounts {
				t.Fatalf("mount count = %d, want %d (got %+v)", len(config.Mounts), tc.wantMounts, config.Mounts)
			}
			hasMount := func(src, dest, mode string) bool {
				return slices.ContainsFunc(config.Mounts, func(m specs.Mount) bool {
					return m.Type == bindOption && m.Source == src && m.Destination == dest && slices.Contains(m.Options, mode)
				})
			}
			if !hasMount(source, "/data", roOption) {
				t.Errorf("missing read-only Workflow volume: %+v", config.Mounts)
			}
			if tc.file != nil && !hasMount(tc.file.Name(), messagePath, rwOption) {
				t.Errorf("missing writable message file: %+v", config.Mounts)
			}
		})
	}
}
