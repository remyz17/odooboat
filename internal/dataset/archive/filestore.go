package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ErrUnsafeEntry: a filestore entry that could escape the filestore or is
// not a plain file or directory.
var ErrUnsafeEntry = errors.New("unsafe filestore entry")

// ErrNotFilestore: a source whose top level is not Odoo's filestore
// layout, such as a doubled wrapper directory.
var ErrNotFilestore = errors.New("not an Odoo filestore")

// shardName is the shape of Odoo's own filestore directories.
var shardName = regexp.MustCompile(`^[0-9a-f]{2}$`)

// odooTop reports whether a top-level name belongs in a filestore: a shard
// or Odoo's garbage-collection checklist.
func odooTop(name string) bool { return shardName.MatchString(name) || name == "checklist" }

// junk reports metadata that archivers add beside the data: macOS's
// __MACOSX tree, .DS_Store and AppleDouble ._ files. It is never restored.
func junk(name string) bool {
	segments := strings.Split(strings.ReplaceAll(name, `\`, "/"), "/")
	if slices.Contains(segments, "__MACOSX") {
		return true
	}
	base := path.Base(strings.TrimSuffix(strings.ReplaceAll(name, `\`, "/"), "/"))
	return base == ".DS_Store" || strings.HasPrefix(base, "._")
}

// checkLayout refuses a source whose top level, once strip is removed, is
// not shards and the checklist.
func checkLayout(names []string, strip string) error {
	for _, n := range names {
		rel := stripWrapper(strings.TrimSuffix(n, "/"), strip)
		if rel == "" {
			continue
		}
		top, _, _ := strings.Cut(rel, "/")
		if !odooTop(top) {
			return fmt.Errorf("%w: top-level entry %q is not one of Odoo's filestore directories", ErrNotFilestore, top)
		}
	}
	return nil
}

// entry is one filestore entry, whatever its source.
type entry struct {
	name  string // as in the source, slash-separated
	dir   bool
	size  int64
	mtime time.Time
	open  func() (io.ReadCloser, error)
}

func unsafe(name, why string) error {
	return fmt.Errorf("%w %q: %s", ErrUnsafeEntry, name, why)
}

// clean returns name relative and cleaned, "" for the root itself, or an
// error for an absolute name or one with a .. segment.
func clean(name string) (string, error) {
	slashed := strings.ReplaceAll(name, `\`, "/")
	if strings.HasPrefix(slashed, "/") || filepath.VolumeName(name) != "" {
		return "", unsafe(name, "absolute path")
	}
	if slices.Contains(strings.Split(slashed, "/"), "..") {
		return "", unsafe(name, "parent directory segment")
	}
	c := path.Clean(slashed)
	if c == "." {
		return "", nil
	}
	return c, nil
}

// walk calls fn for each entry of a filestore source; it refuses entries
// that are neither files nor directories.
func walk(format Format, src string, fn func(entry) error) error {
	switch format {
	case Dir:
		// WalkDir does not follow a symlinked root.
		root, err := filepath.EvalSymlinks(src)
		if err != nil {
			return err
		}
		src = root
		return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(src, p)
			if err != nil || rel == "." {
				return err
			}
			name := filepath.ToSlash(rel)
			if !d.IsDir() && !d.Type().IsRegular() {
				return unsafe(name, "not a regular file or directory")
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			return fn(entry{name: name, dir: d.IsDir(), size: info.Size(), mtime: info.ModTime(),
				open: func() (io.ReadCloser, error) { return os.Open(p) }})
		})
	case Zip:
		z, err := zip.OpenReader(src)
		if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
			return err
		}
		defer z.Close()
		return walkZip(z.File, fn)
	case Tar, TarGz:
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		var r io.Reader = f
		if format == TarGz {
			gz, err := gzip.NewReader(f)
			if err != nil {
				return err
			}
			defer gz.Close()
			r = gz
		}
		return walkTar(tar.NewReader(r), fn)
	}
	return fmt.Errorf("%w: filestore format %s", ErrUnsupported, format)
}

func walkZip(files []*zip.File, fn func(entry) error) error {
	for _, f := range files {
		mode := f.Mode()
		isDir := mode.IsDir() || strings.HasSuffix(f.Name, "/")
		if !isDir && !mode.IsRegular() {
			return unsafe(f.Name, "not a regular file or directory")
		}
		f := f
		if err := fn(entry{name: f.Name, dir: isDir, size: int64(f.UncompressedSize64), mtime: f.Modified,
			open: func() (io.ReadCloser, error) { return f.Open() }}); err != nil {
			return err
		}
	}
	return nil
}

func walkTar(r *tar.Reader, fn func(entry) error) error {
	for {
		h, err := r.Next()
		if err == io.EOF {
			return nil
		}
		if errors.Is(err, tar.ErrInsecurePath) {
			return unsafe(h.Name, "insecure path")
		}
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		default:
			return unsafe(h.Name, "not a regular file or directory")
		}
		if err := fn(entry{name: h.Name, dir: h.Typeflag == tar.TypeDir, size: h.Size, mtime: h.ModTime,
			open: func() (io.ReadCloser, error) { return io.NopCloser(r), nil }}); err != nil {
			return err
		}
	}
}

// wrapper returns the single top-level directory that wraps every name,
// unless it is shard-named, so it can be stripped; "" otherwise.
func wrapper(names []string) string {
	top := ""
	deeper := false
	for _, n := range names {
		first, rest, found := strings.Cut(n, "/")
		switch {
		case top == "":
			top = first
		case first != top:
			return ""
		}
		if found && rest != "" {
			deeper = true
		} else if !found {
			// A file at the top level: nothing wraps it.
			return ""
		}
	}
	if !deeper || shardName.MatchString(top) {
		return ""
	}
	return top + "/"
}

// names lists the cleaned names of a source, checking each, and adds up
// the size of its files; junk is left out.
func names(format Format, src string, strip string) ([]string, int64, error) {
	var out []string
	var size int64
	err := walk(format, src, func(e entry) error {
		if junk(e.name) {
			return nil
		}
		name, err := clean(e.name)
		if err != nil {
			return err
		}
		if !e.dir {
			size += e.size
		}
		if e.dir && name != "" {
			name += "/"
		}
		if name != "" {
			out = append(out, strings.TrimPrefix(name, strip))
		}
		return nil
	})
	return out, size, err
}

// CheckFilestore walks a filestore source and returns its first unsafe
// entry, without writing anything.
func CheckFilestore(format Format, src string) error {
	all, _, err := names(format, src, "")
	if err != nil {
		return err
	}
	return checkLayout(all, wrapper(all))
}

// CheckOdooZipFilestore does the same for an Odoo zip's filestore entries.
func CheckOdooZipFilestore(files []*zip.File) error {
	var all []string
	err := walkZip(files, func(e entry) error {
		if junk(e.name) {
			return nil
		}
		name, err := clean(strings.TrimPrefix(e.name, "filestore/"))
		if err == nil && name != "" {
			if e.dir {
				name += "/"
			}
			all = append(all, name)
		}
		return err
	})
	if err != nil {
		return err
	}
	return checkLayout(all, "")
}

// WriteFilestoreTar writes a filestore source as a tar of regular files and
// directories with relative names, a wrapping directory stripped. It
// returns the number of files. expect receives the size of all files before
// the first is copied, and content a copy of each file's bytes.
func WriteFilestoreTar(dst io.Writer, format Format, src string, expect func(int64), content io.Writer) (int, error) {
	all, size, err := names(format, src, "")
	if err != nil {
		return 0, err
	}
	expect(size)
	strip := wrapper(all)
	if err := checkLayout(all, strip); err != nil {
		return 0, err
	}
	w := tar.NewWriter(dst)
	files := 0
	err = walk(format, src, func(e entry) error {
		if junk(e.name) {
			return nil
		}
		name, err := clean(e.name)
		if err != nil {
			return err
		}
		n, err := writeEntry(w, content, e, stripWrapper(name, strip))
		files += n
		return err
	})
	if err != nil {
		return files, err
	}
	return files, w.Close()
}

// WriteOdooZipFilestoreTar writes an Odoo zip's filestore entries as a tar,
// without the filestore/ prefix; expect and content are as for
// WriteFilestoreTar.
func WriteOdooZipFilestoreTar(dst io.Writer, entries []*zip.File, expect func(int64), content io.Writer) (int, error) {
	if err := CheckOdooZipFilestore(entries); err != nil {
		return 0, err
	}
	var size int64
	for _, f := range entries {
		if !junk(f.Name) {
			size += int64(f.UncompressedSize64)
		}
	}
	expect(size)
	w := tar.NewWriter(dst)
	files := 0
	err := walkZip(entries, func(e entry) error {
		if junk(e.name) {
			return nil
		}
		name, err := clean(strings.TrimPrefix(e.name, "filestore/"))
		if err != nil {
			return err
		}
		n, err := writeEntry(w, content, e, name)
		files += n
		return err
	})
	if err != nil {
		return files, err
	}
	return files, w.Close()
}

// stripWrapper removes the wrapping directory strip ("top/") from a
// cleaned name; the wrapper itself becomes the root, "".
func stripWrapper(name, strip string) string {
	if strip == "" || name+"/" == strip {
		if strip != "" {
			return ""
		}
		return name
	}
	return strings.TrimPrefix(name, strip)
}

// writeEntry writes e under name; the root and the stripped wrapper itself
// write nothing. content receives a copy of the file's bytes.
func writeEntry(w *tar.Writer, content io.Writer, e entry, name string) (int, error) {
	if name == "" {
		return 0, nil
	}
	if e.dir {
		return 0, w.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: e.mtime})
	}
	if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: e.size, ModTime: e.mtime}); err != nil {
		return 0, err
	}
	r, err := e.open()
	if err != nil {
		return 0, err
	}
	defer r.Close()
	if _, err := io.CopyN(io.MultiWriter(w, content), r, e.size); err != nil {
		return 0, fmt.Errorf("copying %s: %w", name, err)
	}
	return 1, nil
}
