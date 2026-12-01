package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeZip writes a zip of name → content entries.
func writeZip(t *testing.T, path string, entries map[string]string, order ...string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := zip.NewWriter(f)
	if len(order) == 0 {
		for name := range entries {
			order = append(order, name)
		}
	}
	for _, name := range order {
		e, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(e, entries[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// tarBytes builds a tar of regular files.
func tarBytes(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for name, content := range entries {
		if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeFile(t *testing.T, path string, b []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDetectDatabase(t *testing.T) {
	dir := t.TempDir()
	odooZip := filepath.Join(dir, "backup.zip")
	writeZip(t, odooZip, map[string]string{"dump.sql": "SET a;\n", "manifest.json": `{"major_version": "18.0", "version": "18.0"}`})
	notOdoo := filepath.Join(dir, "other.zip")
	writeZip(t, notOdoo, map[string]string{"x.txt": "x"})
	pgDir := filepath.Join(dir, "pgdir")
	writeFile(t, filepath.Join(pgDir, "toc.dat"), []byte("x"))

	for _, tc := range []struct {
		name, path string
		want       Format
	}{
		{"odoo zip", odooZip, OdooZip},
		{"zip without dump.sql", notOdoo, Unknown},
		{"custom", writeFile(t, filepath.Join(dir, "a.dump"), append([]byte("PGDMP\x01\x0f\x00"), make([]byte, 64)...)), PgCustom},
		{"custom named .zip", writeFile(t, filepath.Join(dir, "x.zip"), append([]byte("PGDMP\x01\x0f\x00"), make([]byte, 64)...)), PgCustom},
		{"plain", writeFile(t, filepath.Join(dir, "a.sql"), []byte("-- PostgreSQL database dump\n")), PlainSQL},
		{"tar", writeFile(t, filepath.Join(dir, "a.tar"), tarBytes(t, map[string]string{"toc.dat": "x"})), PgTar},
		{"directory", pgDir, PgDirectory},
		{"binary", writeFile(t, filepath.Join(dir, "a.bin"), []byte("\x00\x01")), Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DetectDatabase(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if got.Format != tc.want {
				t.Fatalf("format = %q, want %q", got.Format, tc.want)
			}
			switch tc.want {
			case OdooZip:
				if got.Manifest == nil || got.Manifest.MajorVersion != "18.0" {
					t.Errorf("manifest = %+v", got.Manifest)
				}
			case PgCustom:
				if got.Archive != (ArchiveVersion{1, 15, 0}) || got.Archive.String() != "1.15" {
					t.Errorf("archive = %+v (%s)", got.Archive, got.Archive)
				}
			}
		})
	}
}

func TestSupported(t *testing.T) {
	for _, f := range []Format{OdooZip, PgCustom} {
		if err := (Database{Format: f}).Supported(); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	for _, f := range []Format{PlainSQL, PgTar, PgDirectory, Unknown} {
		err := (Database{Format: f}).Supported()
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "is not supported yet") {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestDetectFilestore(t *testing.T) {
	dir := t.TempDir()
	fsDir := filepath.Join(dir, "fs")
	writeFile(t, filepath.Join(fsDir, "aa", "x"), []byte("x"))
	z := filepath.Join(dir, "fs.zip")
	writeZip(t, z, map[string]string{"aa/x": "x"})
	tb := tarBytes(t, map[string]string{"aa/x": "x"})
	for _, tc := range []struct {
		name, path string
		want       Format
	}{
		{"dir", fsDir, Dir},
		{"zip", z, Zip},
		{"tar", writeFile(t, filepath.Join(dir, "fs.tar"), tb), Tar},
		{"tar.gz", writeFile(t, filepath.Join(dir, "fs.tgz"), gzipBytes(t, tb)), TarGz},
		{"gzip of text", writeFile(t, filepath.Join(dir, "t.gz"), gzipBytes(t, []byte("hello"))), Unknown},
	} {
		got, err := DetectFilestore(tc.path)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestCheckArchive(t *testing.T) {
	for _, tc := range []struct {
		v     ArchiveVersion
		major int
		ok    bool
	}{
		{ArchiveVersion{1, 15, 0}, 16, true},
		{ArchiveVersion{1, 16, 0}, 16, false},
		{ArchiveVersion{1, 14, 0}, 12, true},
		{ArchiveVersion{1, 15, 0}, 15, false},
		{ArchiveVersion{1, 16, 0}, 17, true},
	} {
		err := CheckArchive(tc.v, tc.major)
		if tc.ok != (err == nil) {
			t.Errorf("%s on %d: %v", tc.v, tc.major, err)
		}
		if !tc.ok && (!errors.Is(err, ErrTooNew) || !strings.Contains(err.Error(), tc.v.String())) {
			t.Errorf("%s on %d: %v", tc.v, tc.major, err)
		}
	}
	err := CheckArchive(ArchiveVersion{1, 16, 0}, 16)
	if !strings.Contains(err.Error(), "1.16") || !strings.Contains(err.Error(), "1.15") {
		t.Errorf("message %q", err)
	}
}

func TestOpenOdooZip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.zip")
	writeZip(t, path, map[string]string{"dump.sql": "SET a;\n", "filestore/aa/x": "1", "filestore/bb/y": "2", "manifest.json": "{}"},
		"dump.sql", "filestore/aa/x", "filestore/bb/y", "manifest.json")
	z, err := OpenOdooZip(path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	r, err := z.DumpSQL()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	r.Close()
	if string(b) != "SET a;\n" {
		t.Errorf("dump = %q", b)
	}
	var names []string
	for _, f := range z.Filestore() {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "filestore/aa/x,filestore/bb/y" {
		t.Errorf("filestore = %v", names)
	}
}
