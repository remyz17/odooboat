package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dotTar builds a tar as tar -c -C dir . writes it.
func dotTar(t *testing.T, withFile bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	w.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	if withFile {
		w.WriteHeader(&tar.Header{Name: "./aa/", Typeflag: tar.TypeDir, Mode: 0o755})
		w.WriteHeader(&tar.Header{Name: "./aa/x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
		w.Write([]byte("1"))
		w.WriteHeader(&tar.Header{Name: "./checklist/", Typeflag: tar.TypeDir, Mode: 0o755})
	}
	w.Close()
	return buf.Bytes()
}

func writeOdooZip(t *testing.T, filestore []byte) (string, int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "out.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	z := NewOdooZipWriter(f)
	d, err := z.Dump()
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(d, "SET a;\n")
	files, err := z.AddFilestoreTar(bytes.NewReader(filestore))
	if err != nil {
		t.Fatal(err)
	}
	if err := z.Manifest([]byte(`{"major_version": "18.0"}`)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return path, files
}

func TestOdooZipWriterRoundTrip(t *testing.T) {
	path, files := writeOdooZip(t, dotTar(t, true))
	if files != 1 {
		t.Fatalf("files = %d", files)
	}
	d, err := DetectDatabase(path)
	if err != nil || d.Format != OdooZip || d.Manifest == nil || d.Manifest.MajorVersion != "18.0" {
		t.Fatalf("detect = %+v, %v", d, err)
	}
	r, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var names []string
	for _, f := range r.File {
		names = append(names, f.Name)
		if f.Method != zip.Deflate {
			t.Errorf("%s: method %d", f.Name, f.Method)
		}
	}
	got := strings.Join(names, ",")
	if !strings.HasPrefix(got, "dump.sql,filestore/") || !strings.HasSuffix(got, ",manifest.json") || !strings.Contains(got, "filestore/aa/x") {
		t.Fatalf("entries = %s", got)
	}
	z, err := OpenOdooZip(path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	if err := CheckOdooZipFilestore(z.Filestore()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if n, err := WriteOdooZipFilestoreTar(&out, z.Filestore(), func(int64) {}, io.Discard); err != nil || n != 1 {
		t.Fatalf("n = %d, err = %v", n, err)
	}
	if _, content := readTar(t, out.Bytes()); content["aa/x"] != "1" {
		t.Fatalf("content = %v", content)
	}
}

func TestOdooZipWriterNoFilestore(t *testing.T) {
	path, files := writeOdooZip(t, dotTar(t, false))
	d, err := DetectDatabase(path)
	if err != nil || d.Format != OdooZip || files != 0 {
		t.Fatalf("detect = %+v, %v, files %d", d, err, files)
	}
	z, _ := OpenOdooZip(path)
	defer z.Close()
	if n := len(z.Filestore()); n != 0 {
		t.Fatalf("filestore entries = %d", n)
	}
}

func TestOdooZipWriterRefusesLinks(t *testing.T) {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	w.WriteHeader(&tar.Header{Name: "./aa/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	w.Close()
	z := NewOdooZipWriter(io.Discard)
	z.Dump()
	if _, err := z.AddFilestoreTar(&buf); !errors.Is(err, ErrUnsafeEntry) {
		t.Fatalf("err = %v", err)
	}
}

func TestOdooZipWriterMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 256 MiB")
	}
	// Deflated repeated lines are tiny, so the input side is sampled.
	s := &sampled{base: liveHeap()}
	z := NewOdooZipWriter(io.Discard)
	d, err := z.Dump()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(d, io.TeeReader(&lines{left: 256 << 20}, s)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if s.written < 256<<20-100 || s.peak > 32<<20 {
		t.Fatalf("read %d, heap peaked at %d MiB", s.written, s.peak>>20)
	}
}
