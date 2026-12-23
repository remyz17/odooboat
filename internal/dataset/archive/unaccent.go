package archive

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// createUnaccent is how pg_dump creates the extension where Odoo puts it.
const createUnaccent = "CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA public;"

// HasUnaccent reports whether the plain SQL of a dump creates the unaccent
// extension in the public schema. pg_dump creates every extension before
// the first table, so it reads no further than that.
func HasUnaccent(src io.Reader) (bool, error) {
	r := bufio.NewReaderSize(src, 64<<10)
	for start := true; ; {
		line, more, err := r.ReadLine()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if start {
			switch {
			case !more && string(line) == createUnaccent:
				return true, nil
			case bytes.HasPrefix(line, []byte("CREATE TABLE ")):
				return false, nil
			}
		}
		start = !more
	}
}
