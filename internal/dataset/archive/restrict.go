package archive

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
)

var (
	restrictLine   = regexp.MustCompile(`^\\restrict \S+$`)
	unrestrictLine = regexp.MustCompile(`^\\unrestrict \S+$`)
	// vectorCommentLine is the whole statement, so a comment of several lines
	// is never cut.
	vectorCommentLine = regexp.MustCompile(`^COMMENT ON EXTENSION ` + vectorExtension + ` IS '(?:[^']|'')*';$`)
)

// FilterDump streams a plain SQL dump, dropping only what must not run:
//
//   - pg_dump's own restriction (ADR 0012 A2.4): a \restrict line before the
//     first line that is neither empty nor a -- comment, and a \unrestrict line
//     that is the last non-empty line;
//   - the first comment on the extension vector before the first table, which
//     only the extension's owner, the superuser, may write (ADR 0016 §4).
//
// Anywhere else, such a line is data, for example a COPY row starting with an
// escaped carriage return, and passes unchanged.
func FilterDump(dst io.Writer, src io.Reader) error {
	r := bufio.NewReaderSize(src, 64<<10)
	f := dumpFilter{dst: dst, header: true, beforeTables: true}
	for {
		line, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// A line this long is never one to drop: stream it.
			f.header = false
			if ferr := f.flush(); ferr != nil {
				return ferr
			}
			for errors.Is(err, bufio.ErrBufferFull) {
				if _, werr := dst.Write(line); werr != nil {
					return werr
				}
				line, err = r.ReadSlice('\n')
			}
			if _, werr := dst.Write(line); werr != nil {
				return werr
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			continue
		}
		if err != nil && err != io.EOF {
			return err
		}
		if len(line) > 0 {
			if werr := f.line(line); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			// A held \unrestrict was the last non-empty line: drop it.
			if f.pending != nil {
				_, werr := dst.Write(f.blanks)
				return werr
			}
			return nil
		}
	}
}

type dumpFilter struct {
	dst io.Writer
	// header holds until the first statement, beforeTables until the first
	// table or the dropped comment.
	header, beforeTables bool
	restrictDropped      bool
	// pending holds a \unrestrict candidate and blanks the empty lines after
	// it, until a later non-empty line shows it was not the last.
	pending, blanks []byte
}

func (f *dumpFilter) flush() error {
	if f.pending == nil {
		return nil
	}
	if _, err := f.dst.Write(f.pending); err != nil {
		return err
	}
	if _, err := f.dst.Write(f.blanks); err != nil {
		return err
	}
	f.pending, f.blanks = nil, f.blanks[:0]
	return nil
}

func (f *dumpFilter) line(line []byte) error {
	text := bytes.TrimRight(line, "\r\n")
	switch {
	case f.header && !f.restrictDropped && restrictLine.Match(text):
		f.restrictDropped = true
		return nil
	case len(text) == 0:
		if f.pending != nil {
			f.blanks = append(f.blanks, line...)
			return nil
		}
		_, err := f.dst.Write(line)
		return err
	}
	if !bytes.HasPrefix(text, []byte("--")) {
		f.header = false
	}
	if err := f.flush(); err != nil {
		return err
	}
	if f.beforeTables {
		dropped := vectorCommentLine.Match(text)
		f.beforeTables = !dropped && !bytes.HasPrefix(text, createTable)
		if dropped {
			return nil
		}
	}
	if unrestrictLine.Match(text) {
		f.pending = append([]byte(nil), line...)
		return nil
	}
	_, err := f.dst.Write(line)
	return err
}

// RestrictKey returns a random key for psql's \restrict.
func RestrictKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
