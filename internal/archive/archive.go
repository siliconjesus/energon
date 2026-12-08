// Package archive moves job inputs and results as tar streams, unpacking only
// regular files and directories, never outside the destination.
package archive

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// MaxFiles caps the number of files one archive may unpack.
const MaxFiles = 10000

// Write streams the regular files under dir as a tar (gzip-compressed when
// gz is true). A missing dir gives an empty archive.
func Write(w io.Writer, dir string, gz bool) error {
	var zw *gzip.Writer
	if gz {
		zw = gzip.NewWriter(w)
		w = zw
	}
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == dir {
				return fs.SkipAll
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: filepath.ToSlash(rel), Mode: 0o644, Size: info.Size(), ModTime: info.ModTime(), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.CopyN(tw, f, info.Size())
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if zw != nil {
		return zw.Close()
	}
	return nil
}

// SafeRel cleans an archive member name and rejects names that could land
// outside the destination (absolute, "..", drive letters).
func SafeRel(name string) (string, bool) {
	name = path.Clean(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == "" || strings.HasPrefix(name, "/") || name == ".." ||
		strings.HasPrefix(name, "../") || strings.Contains(name, ":") {
		return "", false
	}
	return name, true
}

// Extract unpacks a tar (gzip-compressed when gz is true) into dst, which must
// exist. It returns the number of files and fails once more than limit bytes
// would be written. Links, devices and unsafe names are skipped.
func Extract(r io.Reader, dst string, limit int64, gz bool) (int, error) {
	if gz {
		zr, err := gzip.NewReader(r)
		if err != nil {
			return 0, fmt.Errorf("not gzip: %w", err)
		}
		defer zr.Close()
		r = zr
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	tr := tar.NewReader(r)
	var total int64
	files := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return files, err
		}
		rel, ok := SafeRel(h.Name)
		if !ok {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(rel, 0o750); err != nil {
				return files, err
			}
		case tar.TypeReg:
			files++
			if files > MaxFiles {
				return files, fmt.Errorf("more than %d files", MaxFiles)
			}
			if d := path.Dir(rel); d != "." {
				if err := root.MkdirAll(d, 0o750); err != nil {
					return files, err
				}
			}
			f, err := root.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
			if err != nil {
				return files, err
			}
			n, err := io.Copy(f, io.LimitReader(tr, limit-total+1))
			cerr := f.Close()
			if err != nil {
				return files, err
			}
			if cerr != nil {
				return files, cerr
			}
			total += n
			if total > limit {
				return files, fmt.Errorf("archive larger than %d MiB", limit>>20)
			}
		}
	}
}
