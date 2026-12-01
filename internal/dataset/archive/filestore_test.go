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

// readTar returns the names of a tar and the content of its files.
func readTar(t *testing.T, b []byte) ([]string, map[string]string) {
	t.Helper()
	r := tar.NewReader(bytes.NewReader(b))
	var names []string
	files := map[string]string{}
	for {
		h, err := r.Next()
		if err == io.EOF {
			return names, files
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		if h.Typeflag == tar.TypeReg {
			c, _ := io.ReadAll(r)
			files[h.Name] = string(c)
		}
	}
}

// sources writes the same filestore, aa/aaf4c6 = hello under top, in each form.
func sources(t *testing.T, top string) map[Format]string {
	t.Helper()
	dir := t.TempDir()
	name := top + "aa/aaf4c6"
	fsDir := filepath.Join(dir, "dirsrc")
	writeFile(t, filepath.Join(fsDir, filepath.FromSlash(name)), []byte("hello"))
	z := filepath.Join(dir, "fs.zip")
	writeZip(t, z, map[string]string{name: "hello"})
	tb := tarBytes(t, map[string]string{name: "hello"})
	return map[Format]string{
		Dir:   fsDir,
		Zip:   z,
		Tar:   writeFile(t, filepath.Join(dir, "fs.tar"), tb),
		TarGz: writeFile(t, filepath.Join(dir, "fs.tgz"), gzipBytes(t, tb)),
	}
}

func TestWriteFilestoreTar(t *testing.T) {
	for format, path := range sources(t, "myfs/") {
		t.Run(string(format), func(t *testing.T) {
			var out bytes.Buffer
			n, err := WriteFilestoreTar(&out, format, path)
			if err != nil {
				t.Fatal(err)
			}
			names, files := readTar(t, out.Bytes())
			if n != 1 || files["aa/aaf4c6"] != "hello" {
				t.Fatalf("n = %d, names %v, files %v", n, names, files)
			}
			for _, name := range names {
				if name != "aa/" && name != "aa/aaf4c6" {
					t.Errorf("unexpected entry %q", name)
				}
			}
		})
	}
}

func TestWriteFilestoreTarShardRoot(t *testing.T) {
	for format, path := range sources(t, "") {
		var out bytes.Buffer
		if _, err := WriteFilestoreTar(&out, format, path); err != nil {
			t.Fatal(err)
		}
		if _, files := readTar(t, out.Bytes()); files["aa/aaf4c6"] != "hello" {
			t.Errorf("%s: files %v", format, files)
		}
	}
}

func unsafeZip(t *testing.T, name string, symlink bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "u.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	h := &zip.FileHeader{Name: name, Method: zip.Store}
	if symlink {
		h.SetMode(os.ModeSymlink | 0o777)
	}
	e, _ := w.CreateHeader(h)
	io.WriteString(e, "target")
	w.Close()
	f.Close()
	return path
}

func unsafeTar(t *testing.T, name string, typ byte) string {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	h := &tar.Header{Name: name, Typeflag: typ, Mode: 0o644}
	if typ == tar.TypeSymlink {
		h.Linkname = "/etc/passwd"
	} else {
		h.Size = 1
	}
	w.WriteHeader(h)
	if typ == tar.TypeReg {
		w.Write([]byte("x"))
	}
	w.Close()
	return writeFile(t, filepath.Join(t.TempDir(), "u.tar"), buf.Bytes())
}

func TestUnsafeEntries(t *testing.T) {
	cases := []struct {
		format     Format
		path, name string
	}{
		{Zip, unsafeZip(t, "a/../../x", false), "a/../../x"},
		{Zip, unsafeZip(t, "/etc/x", false), "/etc/x"},
		{Zip, unsafeZip(t, "link", true), "link"},
		{Tar, unsafeTar(t, "a/../../x", tar.TypeReg), "a/../../x"},
		{Tar, unsafeTar(t, "/etc/x", tar.TypeReg), "/etc/x"},
		{Tar, unsafeTar(t, "link", tar.TypeSymlink), "link"},
	}
	for _, tc := range cases {
		err := CheckFilestore(tc.format, tc.path)
		if !errors.Is(err, ErrUnsafeEntry) || !strings.Contains(err.Error(), tc.name) {
			t.Errorf("check %s %q: %v", tc.format, tc.name, err)
		}
		_, err = WriteFilestoreTar(io.Discard, tc.format, tc.path)
		if !errors.Is(err, ErrUnsafeEntry) {
			t.Errorf("write %s %q: %v", tc.format, tc.name, err)
		}
	}
}

func TestUnsafeDirSymlink(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "aa", "x"), []byte("x"))
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "aa", "link")); err != nil {
		t.Fatal(err)
	}
	if err := CheckFilestore(Dir, dir); !errors.Is(err, ErrUnsafeEntry) {
		t.Fatalf("err = %v", err)
	}
}

func TestWriteOdooZipFilestoreTar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.zip")
	writeZip(t, path, map[string]string{"dump.sql": "", "filestore/aa/x": "1"}, "dump.sql", "filestore/aa/x")
	z, err := OpenOdooZip(path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var out bytes.Buffer
	n, err := WriteOdooZipFilestoreTar(&out, z.Filestore())
	if err != nil || n != 1 {
		t.Fatalf("n = %d, err = %v", n, err)
	}
	if _, files := readTar(t, out.Bytes()); files["aa/x"] != "1" {
		t.Fatalf("files %v", files)
	}

	bad := filepath.Join(t.TempDir(), "bad.zip")
	writeZip(t, bad, map[string]string{"dump.sql": "", "filestore/../x": "1"}, "dump.sql", "filestore/../x")
	zb, err := OpenOdooZip(bad)
	if err != nil {
		t.Fatal(err)
	}
	defer zb.Close()
	if _, err := WriteOdooZipFilestoreTar(io.Discard, zb.Filestore()); !errors.Is(err, ErrUnsafeEntry) {
		t.Fatalf("err = %v", err)
	}
	if err := CheckOdooZipFilestore(zb.Filestore()); !errors.Is(err, ErrUnsafeEntry) {
		t.Fatalf("check err = %v", err)
	}
}
