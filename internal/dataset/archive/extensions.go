package archive

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
)

// Extension is a PostgreSQL extension that a dump creates.
type Extension struct{ Name, Schema string }

// createExtensionRe is how pg_dump creates an extension.
var createExtensionRe = regexp.MustCompile(`^CREATE EXTENSION IF NOT EXISTS ("[^"]+"|\S+) WITH SCHEMA ("[^"]+"|[^\s;]+);$`)

// createTable begins a table, before which pg_dump writes every extension.
var createTable = []byte("CREATE TABLE ")

// Extensions lists the extensions that the plain SQL of a dump creates.
// pg_dump creates every extension before the first table, so it reads no
// further than that.
func Extensions(src io.Reader) ([]Extension, error) {
	r := bufio.NewReaderSize(src, 64<<10)
	var exts []Extension
	for start := true; ; {
		line, more, err := r.ReadLine()
		if errors.Is(err, io.EOF) {
			return exts, nil
		}
		if err != nil {
			return nil, err
		}
		if start {
			if bytes.HasPrefix(line, createTable) {
				return exts, nil
			}
			if m := createExtensionRe.FindSubmatch(line); m != nil && !more {
				exts = append(exts, Extension{Name: strings.Trim(string(m[1]), `"`), Schema: strings.Trim(string(m[2]), `"`)})
			}
		}
		start = !more
	}
}

// acceptedExtensions are the extensions of the pinned server images that a
// role without superuser rights may create: those PostgreSQL 13 and later
// call trusted (ADR 0015 §3).
var acceptedExtensions = []string{
	"plpgsql", "btree_gin", "btree_gist", "citext", "cube", "dict_int", "fuzzystrmatch", "hstore", "intarray", "isn", "lo",
	"ltree", "pgcrypto", "pg_trgm", "seg", "tablefunc", "tcn", "tsm_system_rows", "tsm_system_time", "unaccent", "uuid-ossp",
}

// vectorExtension is pgvector's. Only a superuser may create it, so odooboat
// does, from PostgreSQL 13 on: the server image of 12 lacks it (ADR 0016).
const vectorExtension = "vector"

// RefusedExtensions names the extensions of exts that neither the role loading
// the backup nor odooboat creates on PostgreSQL major.
func RefusedExtensions(major int, exts []Extension) []string {
	var refused []string
	for _, e := range exts {
		if !slices.Contains(acceptedExtensions, e.Name) && (e.Name != vectorExtension || major < 13) {
			refused = append(refused, e.Name)
		}
	}
	return refused
}
