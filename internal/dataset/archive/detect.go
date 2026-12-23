// Package archive reads the files a dataset is restored from: it detects
// their formats by content, never by extension, reads the Odoo zip and the
// pg_dump custom header, filters plain SQL, and turns any filestore into a
// sanitized tar stream (ADR 0012 §7, §13). It has no runtime types.
package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

type Format string

const (
	OdooZip     Format = "odoo-zip"
	PgCustom    Format = "pg-custom"
	PlainSQL    Format = "plain-sql"
	PgTar       Format = "pg-tar"
	PgDirectory Format = "pg-directory"
	Zip         Format = "zip"
	Tar         Format = "tar"
	TarGz       Format = "tar.gz"
	Dir         Format = "dir"
	Unknown     Format = "unknown"
)

var (
	// ErrUnsupported: a format this version does not restore.
	ErrUnsupported = errors.New("unsupported format")
	// ErrTooNew: an archive the server's pg_restore cannot read.
	ErrTooNew = errors.New("archive too new")
)

// Manifest is the part of an Odoo zip's manifest.json odooboat reads.
type Manifest struct {
	MajorVersion string `json:"major_version"`
	Version      string `json:"version"`
}

// ArchiveVersion is a pg_dump archive format version.
type ArchiveVersion struct{ Major, Minor, Rev int }

func (v ArchiveVersion) String() string { return fmt.Sprintf("%d.%d", v.Major, v.Minor) }

// Database is the database part of a restore.
type Database struct {
	Format   Format
	Path     string
	Manifest *Manifest
	Archive  ArchiveVersion
}

// Supported refuses the formats a later slice restores.
func (d Database) Supported() error {
	switch d.Format {
	case OdooZip, PgCustom:
		return nil
	}
	return fmt.Errorf("%w: format %s is not supported yet; this version restores an Odoo zip or a pg_dump custom archive (-Fc)",
		ErrUnsupported, d.Format)
}

const sniffSize = 4096

func sniff(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, sniffSize)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

func isZip(head []byte) bool  { return bytes.HasPrefix(head, []byte("PK\x03\x04")) }
func isGzip(head []byte) bool { return bytes.HasPrefix(head, []byte{0x1f, 0x8b}) }
func isTar(head []byte) bool  { return len(head) >= 262 && string(head[257:262]) == "ustar" }

// DetectDatabase detects the database part at path.
func DetectDatabase(path string) (Database, error) {
	d := Database{Format: Unknown, Path: path}
	info, err := os.Stat(path)
	if err != nil {
		return d, err
	}
	if info.IsDir() {
		if _, err := os.Stat(filepath.Join(path, "toc.dat")); err == nil {
			d.Format = PgDirectory
		}
		return d, nil
	}
	head, err := sniff(path)
	if err != nil {
		return d, err
	}
	switch {
	case bytes.HasPrefix(head, []byte("PGDMP")):
		d.Format = PgCustom
		if len(head) >= 8 {
			d.Archive = ArchiveVersion{int(head[5]), int(head[6]), int(head[7])}
		}
	case isZip(head):
		z, err := zip.OpenReader(path)
		if err != nil {
			return d, err
		}
		defer z.Close()
		var dump bool
		for _, f := range z.File {
			switch f.Name {
			case "dump.sql":
				dump = true
			case "manifest.json":
				r, err := f.Open()
				if err != nil {
					return d, err
				}
				var m Manifest
				err = json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&m)
				r.Close()
				if err == nil {
					d.Manifest = &m
				}
			}
		}
		if dump {
			d.Format = OdooZip
		} else {
			d.Manifest = nil
		}
	case isTar(head):
		d.Format = PgTar
	case len(head) > 0 && utf8.Valid(trimPartialRune(head)) && !bytes.ContainsRune(head, 0):
		d.Format = PlainSQL
	}
	return d, nil
}

// trimPartialRune drops a rune cut by the sniff window.
func trimPartialRune(b []byte) []byte {
	for i := 0; i < utf8.UTFMax && len(b) > 0; i++ {
		if utf8.Valid(b) {
			return b
		}
		b = b[:len(b)-1]
	}
	return b
}

// DetectFilestore detects the filestore form at path.
func DetectFilestore(path string) (Format, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Unknown, err
	}
	if info.IsDir() {
		return Dir, nil
	}
	head, err := sniff(path)
	if err != nil {
		return Unknown, err
	}
	switch {
	case isZip(head):
		return Zip, nil
	case isTar(head):
		return Tar, nil
	case isGzip(head):
		f, err := os.Open(path)
		if err != nil {
			return Unknown, err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return Unknown, nil
		}
		if _, err := tar.NewReader(gz).Next(); err != nil {
			return Unknown, nil
		}
		return TarGz, nil
	}
	return Unknown, nil
}

// maxArchive is the newest archive format each PostgreSQL major's
// pg_restore reads: K_VERS_MAX in src/bin/pg_dump/pg_backup_archiver.h,
// checked on REL_12_STABLE to REL_18_STABLE (2026-12-01).
var maxArchive = map[int]ArchiveVersion{
	12: {1, 14, 0}, 13: {1, 14, 0}, 14: {1, 14, 0}, 15: {1, 14, 0},
	16: {1, 15, 0}, 17: {1, 16, 0}, 18: {1, 16, 0},
}

// MaxArchiveVersion is the newest format postgresMajor's pg_restore reads.
func MaxArchiveVersion(postgresMajor int) (ArchiveVersion, bool) {
	v, ok := maxArchive[postgresMajor]
	return v, ok
}

// CheckArchive refuses an archive the server's pg_restore cannot read
// (ADR 0012 A1.4). Only major.minor counts, as in pg_restore.
func CheckArchive(v ArchiveVersion, postgresMajor int) error {
	max, ok := MaxArchiveVersion(postgresMajor)
	if !ok {
		return fmt.Errorf("%w: no archive format is known for PostgreSQL %d", ErrTooNew, postgresMajor)
	}
	if v.Major > max.Major || (v.Major == max.Major && v.Minor > max.Minor) {
		return fmt.Errorf("%w: archive format %s is newer than PostgreSQL %d's pg_restore reads (%s)", ErrTooNew, v, postgresMajor, max)
	}
	return nil
}

// OdooZipFile is an open Odoo backup zip.
type OdooZipFile struct{ z *zip.ReadCloser }

// OpenOdooZip opens an Odoo zip for reading entry by entry.
func OpenOdooZip(path string) (*OdooZipFile, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	return &OdooZipFile{z: z}, nil
}

// DumpSQL opens the dump.sql entry.
func (o *OdooZipFile) DumpSQL() (io.ReadCloser, error) {
	for _, f := range o.z.File {
		if f.Name == "dump.sql" {
			return f.Open()
		}
	}
	return nil, fmt.Errorf("%w: the zip has no dump.sql", ErrUnsupported)
}

// DumpSize is the size of dump.sql as the zip announces it, 0 without one.
func (o *OdooZipFile) DumpSize() int64 {
	for _, f := range o.z.File {
		if f.Name == "dump.sql" {
			return int64(f.UncompressedSize64)
		}
	}
	return 0
}

// Filestore lists the entries under filestore/, in archive order.
func (o *OdooZipFile) Filestore() []*zip.File {
	var out []*zip.File
	for _, f := range o.z.File {
		if strings.HasPrefix(f.Name, "filestore/") {
			out = append(out, f)
		}
	}
	return out
}

func (o *OdooZipFile) Close() error { return o.z.Close() }
