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
)

// FilterRestrict streams a plain SQL dump, dropping only pg_dump's own
// restriction (ADR 0012 A2.4): a \restrict line before the first line that
// is neither empty nor a -- comment, and a \unrestrict line that is the
// last non-empty line. Anywhere else, such a line is data, for example a
// COPY row starting with an escaped carriage return, and passes unchanged.
func FilterRestrict(dst io.Writer, src io.Reader) error {
	r := bufio.NewReaderSize(src, 64<<10)
	header, dropped := true, false
	// pending holds a \unrestrict candidate and the blank lines after it,
	// until a later non-empty line shows it was not the last.
	var pending, blanks []byte
	flush := func() error {
		if pending == nil {
			return nil
		}
		if _, err := dst.Write(pending); err != nil {
			return err
		}
		if _, err := dst.Write(blanks); err != nil {
			return err
		}
		pending, blanks = nil, blanks[:0]
		return nil
	}
	for {
		line, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// A line this long is never a restrict line: stream it.
			header = false
			if ferr := flush(); ferr != nil {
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
			if werr := handleLine(dst, line, &header, &dropped, &pending, &blanks, flush); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			// A held \unrestrict was the last non-empty line: drop it.
			if pending != nil {
				_, werr := dst.Write(blanks)
				return werr
			}
			return nil
		}
	}
}

func handleLine(dst io.Writer, line []byte, header, dropped *bool, pending, blanks *[]byte, flush func() error) error {
	text := bytes.TrimRight(line, "\r\n")
	switch {
	case *header && !*dropped && restrictLine.Match(text):
		*dropped = true
		return nil
	case len(text) == 0:
		if *pending != nil {
			*blanks = append(*blanks, line...)
			return nil
		}
		_, err := dst.Write(line)
		return err
	}
	if !bytes.HasPrefix(text, []byte("--")) {
		*header = false
	}
	if err := flush(); err != nil {
		return err
	}
	if unrestrictLine.Match(text) {
		*pending = append([]byte(nil), line...)
		return nil
	}
	_, err := dst.Write(line)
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
