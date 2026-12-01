package archive

import (
	"archive/tar"
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"strings"
)

// OdooZipWriter writes an Odoo backup zip in a stream, in Odoo's entry
// order: dump.sql, filestore/..., manifest.json, every entry deflated as
// Odoo's zip_dir does (ADR 0012 §12).
type OdooZipWriter struct {
	z *zip.Writer
}

func NewOdooZipWriter(w io.Writer) *OdooZipWriter { return &OdooZipWriter{z: zip.NewWriter(w)} }

func (o *OdooZipWriter) create(name string) (io.Writer, error) {
	return o.z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
}

// Dump opens the dump.sql entry; it is the first entry.
func (o *OdooZipWriter) Dump() (io.Writer, error) { return o.create("dump.sql") }

// AddFilestoreTar writes a filestore tar stream, as tar -c -C DIR . writes
// it, as filestore/ file entries. Only files and directories pass;
// directories get no entry of their own, as in Odoo's zip.
func (o *OdooZipWriter) AddFilestoreTar(r io.Reader) (int, error) {
	tr := tar.NewReader(r)
	files := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return files, nil
		}
		if errors.Is(err, tar.ErrInsecurePath) {
			return files, unsafe(h.Name, "insecure path")
		}
		if err != nil {
			return files, err
		}
		name, err := clean(h.Name)
		if err != nil {
			return files, err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			// Odoo's zip_dir writes files only; extraction creates parents.
			continue
		case tar.TypeReg:
			if name == "" {
				continue
			}
			w, err := o.z.CreateHeader(&zip.FileHeader{Name: "filestore/" + name, Method: zip.Deflate, Modified: h.ModTime})
			if err != nil {
				return files, err
			}
			if _, err := io.Copy(w, tr); err != nil {
				return files, fmt.Errorf("copying %s: %w", name, err)
			}
			files++
		default:
			return files, unsafe(strings.TrimPrefix(h.Name, "./"), "not a regular file or directory")
		}
	}
}

// Manifest writes manifest.json, the last entry.
func (o *OdooZipWriter) Manifest(b []byte) error {
	w, err := o.create("manifest.json")
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func (o *OdooZipWriter) Close() error { return o.z.Close() }
