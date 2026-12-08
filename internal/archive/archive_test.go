package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func TestSafeRel(t *testing.T) {
	for in, want := range map[string]string{"a/b.txt": "a/b.txt", "./x": "x", `dir\f`: "dir/f", "a/../b": "b"} {
		if got, ok := SafeRel(in); !ok || got != want {
			t.Errorf("SafeRel(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"../x", "/etc/passwd", "..", "a/../../x", "C:/x", `..\x`, ""} {
		if _, ok := SafeRel(bad); ok {
			t.Errorf("SafeRel(%q) accepted", bad)
		}
	}
}

func TestRoundTripAndHostileArchive(t *testing.T) {
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(src, "sub", "b.bin"), []byte{1, 2, 3}, 0o644)
	var buf bytes.Buffer
	if err := Write(&buf, src, true); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	n, err := Extract(&buf, dst, 1<<20, true)
	if err != nil || n != 2 {
		t.Fatalf("extract: %d files, %v", n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "sub", "b.bin")); !bytes.Equal(b, []byte{1, 2, 3}) {
		t.Fatal("content mismatch")
	}

	// A hostile archive: traversal, absolute path, symlink, then too much data.
	buf.Reset()
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	add := func(h *tar.Header, body string) {
		h.Size = int64(len(body))
		tw.WriteHeader(h)
		tw.Write([]byte(body))
	}
	add(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o644}, "x")
	add(&tar.Header{Name: "/abs", Typeflag: tar.TypeReg, Mode: 0o644}, "x")
	add(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, "")
	add(&tar.Header{Name: "ok", Typeflag: tar.TypeReg, Mode: 0o644}, "fine")
	tw.Close()
	zw.Close()
	dst2 := filepath.Join(t.TempDir(), "d")
	os.Mkdir(dst2, 0o755)
	if n, err := Extract(bytes.NewReader(buf.Bytes()), dst2, 1<<20, true); err != nil || n != 1 {
		t.Fatalf("hostile: %d files, %v; want 1 file", n, err)
	}
	if _, err := os.Lstat(filepath.Join(dst2, "link")); err == nil {
		t.Fatal("symlink was created")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dst2), "escape")); err == nil {
		t.Fatal("path traversal escaped")
	}
	if _, err := Extract(bytes.NewReader(buf.Bytes()), dst2, 2, true); err == nil {
		t.Fatal("size limit not enforced")
	}
}
