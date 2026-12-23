package archive

import (
	"io"
	"strings"
	"testing"
)

func TestHasUnaccent(t *testing.T) {
	const create = "CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA public;\n"
	for _, tc := range []struct {
		name, in string
		want     bool
	}{
		{"among the extensions", "-- c\nSET a;\nCREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;\n" + create + "CREATE TABLE public.t (\n", true},
		{"without it", "SET a;\nCREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;\nCREATE TABLE public.t (\n", false},
		{"in another schema", "CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA tools;\n", false},
		{"in a comment", "-- " + create, false},
		{"in the rows of a table", "CREATE TABLE public.t (\n);\nCOPY public.t (a) FROM stdin;\n" + create + "\\.\n", false},
		{"after a line longer than the buffer", "-- " + strings.Repeat("x", 1<<20) + "\n" + create, true},
		{"at the end of a long line", "-- " + strings.Repeat("x", 1<<20) + create, false},
		{"no final newline", strings.TrimSuffix(create, "\n"), true},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := HasUnaccent(strings.NewReader(tc.in))
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// The tables and their rows are most of a dump: they are not read.
func TestHasUnaccentStopsAtTheFirstTable(t *testing.T) {
	rows := &lines{left: 64 << 20}
	if _, err := HasUnaccent(io.MultiReader(strings.NewReader("SET a;\nCREATE TABLE public.t (\n"), rows)); err != nil {
		t.Fatal(err)
	}
	if read := 64<<20 - rows.left; read > 1<<20 {
		t.Fatalf("read %d bytes after the first table", read)
	}
}
