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
			var out, content bytes.Buffer
			var expected int64
			n, err := WriteFilestoreTar(&out, format, path, func(size int64) { expected = size }, &content)
			if err != nil {
				t.Fatal(err)
			}
			if expected != 5 || content.String() != "hello" {
				t.Errorf("expected %d bytes, content %q", expected, content.String())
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
		if _, err := WriteFilestoreTar(&out, format, path, func(int64) {}, io.Discard); err != nil {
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
		_, err = WriteFilestoreTar(io.Discard, tc.format, tc.path, func(int64) {}, io.Discard)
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
	n, err := WriteOdooZipFilestoreTar(&out, z.Filestore(), func(int64) {}, io.Discard)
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
	if _, err := WriteOdooZipFilestoreTar(io.Discard, zb.Filestore(), func(int64) {}, io.Discard); !errors.Is(err, ErrUnsafeEntry) {
		t.Fatalf("err = %v", err)
	}
	if err := CheckOdooZipFilestore(zb.Filestore()); !errors.Is(err, ErrUnsafeEntry) {
		t.Fatalf("check err = %v", err)
	}
}

func TestSymlinkedFilestoreRoot(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "real", "aa", "x"), []byte("x"))
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "real"), link); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	n, err := WriteFilestoreTar(&out, Dir, link, func(int64) {}, io.Discard)
	if err != nil || n != 1 {
		t.Fatalf("n = %d, err = %v", n, err)
	}
}

func TestJunkIsSkipped(t *testing.T) {
	dir := t.TempDir()
	// A Finder-made zip: the wrapper, then macOS metadata beside it.
	z := filepath.Join(dir, "fs.zip")
	writeZip(t, z, map[string]string{"myfs/aa/x": "1", "__MACOSX/myfs/aa/._x": "junk", "myfs/.DS_Store": "junk"},
		"myfs/aa/x", "__MACOSX/myfs/aa/._x", "myfs/.DS_Store")
	d := filepath.Join(dir, "fsdir")
	writeFile(t, filepath.Join(d, "mydb", "aa", "x"), []byte("1"))
	writeFile(t, filepath.Join(d, ".DS_Store"), []byte("junk"))
	for format, path := range map[Format]string{Zip: z, Dir: d} {
		var out bytes.Buffer
		n, err := WriteFilestoreTar(&out, format, path, func(int64) {}, io.Discard)
		if err != nil || n != 1 {
			t.Fatalf("%s: n = %d, err = %v", format, n, err)
		}
		names, files := readTar(t, out.Bytes())
		if files["aa/x"] != "1" {
			t.Errorf("%s: names %v", format, names)
		}
		for _, name := range names {
			if strings.Contains(name, "DS_Store") || strings.Contains(name, "MACOSX") {
				t.Errorf("%s: junk kept: %q", format, name)
			}
		}
	}
}

func TestNotAnOdooFilestore(t *testing.T) {
	// A doubled wrapper leaves a non-shard top level after stripping one.
	z := filepath.Join(t.TempDir(), "fs.zip")
	writeZip(t, z, map[string]string{"filestore/mydb/aa/x": "1", "filestore/mydb/bb/y": "2"})
	if err := CheckFilestore(Zip, z); !errors.Is(err, ErrNotFilestore) || !strings.Contains(err.Error(), "mydb") {
		t.Fatalf("check: %v", err)
	}
	if _, err := WriteFilestoreTar(io.Discard, Zip, z, func(int64) {}, io.Discard); !errors.Is(err, ErrNotFilestore) {
		t.Fatalf("write: %v", err)
	}
	// Odoo's own checklist directory is allowed beside the shards.
	ok := filepath.Join(t.TempDir(), "ok.zip")
	writeZip(t, ok, map[string]string{"aa/x": "1", "checklist/aa/x": ""})
	if err := CheckFilestore(Zip, ok); err != nil {
		t.Fatalf("checklist: %v", err)
	}
}

// tar -czf - -C filestore/demo . names entries ./, ./aa/, ./aa/x.
func TestDotSlashTar(t *testing.T) {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	w.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	w.WriteHeader(&tar.Header{Name: "./aa/", Typeflag: tar.TypeDir, Mode: 0o755})
	w.WriteHeader(&tar.Header{Name: "./aa/x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
	w.Write([]byte("1"))
	w.Close()
	path := writeFile(t, filepath.Join(t.TempDir(), "fs.tgz"), gzipBytes(t, buf.Bytes()))
	if err := CheckFilestore(TarGz, path); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if n, err := WriteFilestoreTar(&out, TarGz, path, func(int64) {}, io.Discard); err != nil || n != 1 {
		t.Fatalf("n = %d, err = %v", n, err)
	}
}
