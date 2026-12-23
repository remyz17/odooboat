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
			if bytes.HasPrefix(line, []byte("CREATE TABLE ")) {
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

// RefusedExtensions names the extensions of exts that only a superuser may
// create.
func RefusedExtensions(exts []Extension) []string {
	var refused []string
	for _, e := range exts {
		if !slices.Contains(acceptedExtensions, e.Name) {
			refused = append(refused, e.Name)
		}
	}
	return refused
}
