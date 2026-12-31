package archive

import (
	"io"
	"slices"
	"strings"
	"testing"
)

func TestExtensions(t *testing.T) {
	const create = "CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA public;\n"
	unaccent := []Extension{{"unaccent", "public"}}
	for _, tc := range []struct {
		name, in string
		want     []Extension
	}{
		{"in order, quoted or not", "-- c\nSET a;\nCREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;\n" +
			"CREATE EXTENSION IF NOT EXISTS \"uuid-ossp\" WITH SCHEMA public;\nCREATE EXTENSION IF NOT EXISTS hstore WITH SCHEMA \"my tools\";\nCREATE TABLE public.t (\n",
			[]Extension{{"pg_trgm", "public"}, {"uuid-ossp", "public"}, {"hstore", "my tools"}}},
		{"in a comment", "-- " + create, nil},
		{"in the rows of a table", "CREATE TABLE public.t (\n);\nCOPY public.t (a) FROM stdin;\n" + create + "\\.\n", nil},
		{"after a line longer than the buffer", "-- " + strings.Repeat("x", 1<<20) + "\n" + create, unaccent},
		{"at the end of a long line", "-- " + strings.Repeat("x", 1<<20) + create, nil},
		{"no final newline", strings.TrimSuffix(create, "\n"), unaccent},
		{"empty", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Extensions(strings.NewReader(tc.in))
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// The tables and their rows are most of a dump: they are not read.
func TestExtensionsStopsAtTheFirstTable(t *testing.T) {
	rows := &lines{left: 64 << 20}
	if _, err := Extensions(io.MultiReader(strings.NewReader("SET a;\nCREATE TABLE public.t (\n"), rows)); err != nil {
		t.Fatal(err)
	}
	if read := 64<<20 - rows.left; read > 1<<20 {
		t.Fatalf("read %d bytes after the first table", read)
	}
}

func TestRefusedExtensions(t *testing.T) {
	exts := []Extension{{"pg_trgm", "public"}, {"pg_stat_statements", "public"}, {"uuid-ossp", "public"}, {"plpgsql", "pg_catalog"}, {"postgis", "tools"}}
	if got := RefusedExtensions(16, exts); !slices.Equal(got, []string{"pg_stat_statements", "postgis"}) {
		t.Fatalf("got %v", got)
	}
	if got := RefusedExtensions(16, exts[:1]); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	// The server image has pgvector from 13 on (ADR 0016 §1).
	vector := []Extension{{"vector", "public"}}
	for major, want := range map[int][]string{12: {"vector"}, 13: nil, 17: nil} {
		if got := RefusedExtensions(major, vector); !slices.Equal(got, want) {
			t.Errorf("vector on %d: got %v, want %v", major, got, want)
		}
	}
}
