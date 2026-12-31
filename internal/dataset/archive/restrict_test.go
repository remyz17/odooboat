package archive

import (
	"bytes"
	"io"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestFilterDump(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"header and last line", "-- c\n\n\\restrict K\nSET a;\nX\n\\unrestrict K\n", "-- c\n\nSET a;\nX\n"},
		{"restrict after a statement is kept", "SET a;\n\\restrict K\n", "SET a;\n\\restrict K\n"},
		{"COPY data line is kept", "SET a;\nCOPY t FROM stdin;\n\\restrict x\n\\.\n", "SET a;\nCOPY t FROM stdin;\n\\restrict x\n\\.\n"},
		{"unrestrict not last is kept", "SET a;\n\\unrestrict K\nSELECT 1;\n", "SET a;\n\\unrestrict K\nSELECT 1;\n"},
		{"trailing blank lines are kept", "SET a;\n\\unrestrict K\n\n", "SET a;\n\n"},
		{"no final newline", "SET a;\n\\unrestrict K", "SET a;\n"},
		{"no restrict lines", "-- c\nSET a;\n", "-- c\nSET a;\n"},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := FilterDump(&out, strings.NewReader(tc.in)); err != nil {
				t.Fatal(err)
			}
			if out.String() != tc.want {
				t.Fatalf("got %q, want %q", out.String(), tc.want)
			}
		})
	}
}

// Only its owner, the superuser, may comment on vector (ADR 0016 §4). The
// statement is one line before the first table; anything else is kept whole.
func TestFilterDumpVectorComment(t *testing.T) {
	const comment = "COMMENT ON EXTENSION vector IS 'vector data type and ivfflat and hnsw access methods';\n"
	const create = "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;\n"
	const table = "CREATE TABLE public.t (\n    a text\n);\n"
	const rows = "COPY public.t (a) FROM stdin;\n" + comment + "\\.\n"
	for _, tc := range []struct{ name, in, want string }{
		{"before the first table", "SET a;\n" + create + comment + table, "SET a;\n" + create + table},
		{"in the rows of a table", table + rows, table + rows},
		{"dropped, and kept as a row", create + comment + table + rows, create + table + rows},
		{"another extension", "COMMENT ON EXTENSION pg_trgm IS 'x';\n" + table, "COMMENT ON EXTENSION pg_trgm IS 'x';\n" + table},
		{"on several lines", "COMMENT ON EXTENSION vector IS 'two\nlines';\n" + table, "COMMENT ON EXTENSION vector IS 'two\nlines';\n" + table},
		{"cut after an escaped quote", "COMMENT ON EXTENSION vector IS 'it'';\ns';\n" + table, "COMMENT ON EXTENSION vector IS 'it'';\ns';\n" + table},
		{"with an escaped quote", "COMMENT ON EXTENSION vector IS 'it''s';\n" + table, table},
		{"the first one only", comment + "SELECT 1;\n" + comment, "SELECT 1;\n" + comment},
		{"with a restriction", "\\restrict K\n" + create + comment + table + "\\unrestrict K\n", create + table},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := FilterDump(&out, strings.NewReader(tc.in)); err != nil {
				t.Fatal(err)
			}
			if out.String() != tc.want {
				t.Fatalf("got %q, want %q", out.String(), tc.want)
			}
		})
	}
}

func TestFilterDumpLongLine(t *testing.T) {
	long := strings.Repeat("x", 10<<20)
	in := "SET a;\n" + long + "\n"
	var out bytes.Buffer
	if err := FilterDump(&out, strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	if out.String() != in {
		t.Fatalf("long line changed: %d bytes, want %d", out.Len(), len(in))
	}
}

// lines generates n bytes of 100-byte lines without holding them.
type lines struct{ left int64 }

func (l *lines) Read(p []byte) (int, error) {
	if l.left <= 0 {
		return 0, io.EOF
	}
	line := []byte(strings.Repeat("y", 99) + "\n")
	n := 0
	for n+len(line) <= len(p) && l.left > 0 {
		n += copy(p[n:], line)
		l.left -= int64(len(line))
	}
	if n == 0 {
		n = copy(p, line[:len(p)])
		l.left -= int64(n)
	}
	return n, nil
}

// sampled is a writer that samples live heap every 64 MiB, after a
// collection, so garbage of other tests and -race do not count.
type sampled struct {
	written, next int64
	base, peak    uint64
}

func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func (s *sampled) Write(p []byte) (int, error) {
	s.written += int64(len(p))
	if s.written >= s.next {
		if h := liveHeap(); h > s.base {
			s.peak = max(s.peak, h-s.base)
		}
		s.next += 64 << 20
	}
	return len(p), nil
}

func TestFilterDumpMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 512 MiB")
	}
	w := &sampled{base: liveHeap()}
	if err := FilterDump(w, &lines{left: 512 << 20}); err != nil {
		t.Fatal(err)
	}
	if w.written < 512<<20-100 {
		t.Fatalf("written %d", w.written)
	}
	if w.peak > 32<<20 {
		t.Fatalf("heap in use peaked at %d MiB", w.peak>>20)
	}
}

func TestRestrictKey(t *testing.T) {
	a, err := RestrictKey()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := RestrictKey()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a) || a == b {
		t.Fatalf("keys %q, %q", a, b)
	}
}
