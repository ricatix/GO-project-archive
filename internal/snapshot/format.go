package snapshot

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

func validSnapshotPath(name string) bool {
	if !utf8.ValidString(name) || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// ValidateLinks validates the full graph and, if entries have been projected,
// the graph after exclusions. It returns sorted paths of dangling links in the latter.
func ValidateLinks(entries []Entry) ([]string, error) {
	var projected, excluded, hasLink bool
	for _, e := range entries {
		projected = projected || e.Included
		excluded = excluded || !e.Included
		hasLink = hasLink || e.Kind == tar.TypeSymlink
	}
	if !hasLink {
		return nil, nil
	}
	warnings, err := validateLinkView(entries, false, nil)
	if err != nil || !projected || !excluded {
		return warnings, err
	}
	return validateLinkView(entries, true, nil)
}

type linkResolution struct {
	path     string
	dangling bool
}

type linkGraph struct {
	entries     map[string]Entry
	active      map[string]bool
	solved      map[string]linkResolution
	missingName func(parent, leaf string) error
}

func validateLinkView(entries []Entry, onlyIncluded bool, missingName func(parent, leaf string) error) ([]string, error) {
	g := linkGraph{
		entries: make(map[string]Entry, len(entries)), active: make(map[string]bool),
		solved: make(map[string]linkResolution), missingName: missingName,
	}
	for _, e := range entries {
		if !onlyIncluded || e.Included {
			g.entries[e.Path] = e
		}
	}
	var dangling []string
	for _, e := range entries {
		if e.Kind != tar.TypeSymlink || (onlyIncluded && !e.Included) {
			continue
		}
		r, err := g.resolveLink(e)
		if err != nil {
			return nil, err
		}
		if r.dangling {
			dangling = append(dangling, e.Path)
		}
	}
	slices.Sort(dangling)
	return dangling, nil
}

func (g *linkGraph) resolveLink(e Entry) (linkResolution, error) {
	if r, ok := g.solved[e.Path]; ok {
		return r, nil
	}
	if g.active[e.Path] {
		return linkResolution{}, fmt.Errorf("symlink cycle at %q", e.Path)
	}
	if e.Link == "" || strings.HasPrefix(e.Link, "/") || strings.ContainsAny(e.Link, "\\\x00") || !utf8.ValidString(e.Link) {
		return linkResolution{}, fmt.Errorf("unsafe target for symlink %q", e.Path)
	}
	g.active[e.Path] = true
	defer delete(g.active, e.Path)

	r := linkResolution{path: snapshotParent(e.Path)}
	for part := range strings.SplitSeq(e.Link, "/") {
		if r.path != "" && g.entries[r.path].Kind != tar.TypeDir {
			r.dangling = true
		}
		switch part {
		case "", ".":
			continue
		case "..":
			if r.path == "" {
				return linkResolution{}, fmt.Errorf("symlink %q escapes the snapshot", e.Path)
			}
			r.path = snapshotParent(r.path)
		default:
			parent := r.path
			if r.path != "" {
				r.path += "/"
			}
			r.path += part
			if target, ok := g.entries[r.path]; !ok {
				if g.missingName != nil && (parent == "" || g.entries[parent].Kind == tar.TypeDir) {
					if err := g.missingName(parent, part); err != nil {
						return linkResolution{}, fmt.Errorf("symlink %q: %w", e.Path, err)
					}
				}
				r.dangling = true
			} else if target.Kind == tar.TypeSymlink {
				resolved, err := g.resolveLink(target)
				if err != nil {
					return linkResolution{}, err
				}
				r.path = resolved.path
				r.dangling = r.dangling || resolved.dangling
			}
		}
	}
	g.solved[e.Path] = r
	return r, nil
}

func snapshotParent(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[:i]
	}
	return ""
}

func Verify(ctx context.Context, name string) (string, error) {
	fd, err := unix.Open(name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", &os.PathError{Op: "open snapshot", Path: name, Err: err}
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("snapshot payload is not a regular file")
	}
	return verifySnapshot(ctx, f)
}

func verifySnapshot(ctx context.Context, src io.Reader) (string, error) {
	entries, err := readSnapshot(ctx, src, nil)
	if err != nil {
		return "", err
	}
	return Digest(entries, false), nil
}

// readSnapshot checks the format and hashes regular files. A visitor may read
// each body before the parser advances; it must not publish an extracted tree
// before this function validates the footer and the complete symlink graph.
func readSnapshot(ctx context.Context, src io.Reader, visit func(Entry, io.Reader) error) ([]Entry, error) {
	zr, err := zstd.NewReader(cancelReader{ctx, src}, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(8<<20))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	stream := &tarStream{r: cancelReader{ctx, zr}}
	tr := tar.NewReader(stream)
	kinds := map[string]byte{}
	var entries []Entry
	var padding int64
	var buf [64 << 10]byte
	for {
		before := stream.n
		stream.inHeader, stream.nonzero = true, false
		h, err := tr.Next()
		stream.inHeader = false
		if err == io.EOF {
			// archive/tar also returns EOF at a clean block boundary without
			// the required two zero blocks; distinguish that from a footer.
			if stream.nonzero || stream.n-before != padding+1024 {
				return nil, errors.New("snapshot tar footer is missing or truncated")
			}
			var trailing [1]byte
			if _, err := io.ReadFull(stream, trailing[:]); err != io.EOF {
				if err != nil {
					return nil, err
				}
				return nil, errors.New("unexpected data after snapshot tar footer")
			}
			break
		}
		if err != nil {
			return nil, err
		}
		e, err := snapshotHeader(h, kinds)
		if err != nil {
			return nil, err
		}
		if e.Kind == tar.TypeReg {
			e.Hash, err = readSnapshotBody(tr, e, visit, buf[:])
		} else if visit != nil {
			err = visit(e, tr)
		}
		if err != nil {
			return nil, err
		}
		kinds[e.Path] = e.Kind
		entries = append(entries, e)
		padding = (-e.Size) & 511
	}
	if _, err := ValidateLinks(entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func readSnapshotBody(tr *tar.Reader, e Entry, visit func(Entry, io.Reader) error, buf []byte) (string, error) {
	h := sha256.New()
	var body io.Reader = tr
	want := e.Size
	if visit != nil {
		read := &countReader{r: io.TeeReader(tr, h)}
		if err := visit(e, read); err != nil {
			return "", err
		}
		want -= read.n
	}
	n, err := io.CopyBuffer(h, body, buf)
	if err != nil {
		return "", err
	}
	if n != want {
		return "", io.ErrUnexpectedEOF
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func snapshotHeader(h *tar.Header, kinds map[string]byte) (Entry, error) {
	bad := func(reason string) (Entry, error) {
		return Entry{}, fmt.Errorf("invalid snapshot entry %q: %s", h.Name, reason)
	}
	if h.Name == "." {
		if len(kinds) != 0 || h.Typeflag != tar.TypeDir {
			return bad("root must be the first entry and a directory")
		}
	} else if !validSnapshotPath(h.Name) {
		return bad("invalid relative path")
	}
	if _, exists := kinds[h.Name]; exists {
		return bad("duplicate path")
	}
	if parent := snapshotParent(h.Name); parent != "" && kinds[parent] != tar.TypeDir {
		return bad("parent is not a previously declared directory")
	}
	for key := range h.PAXRecords {
		switch key {
		case "path", "linkpath", "size", "mtime":
		default:
			return bad("unsupported PAX metadata")
		}
	}
	if h.Mode < 0 || h.Mode&^0o777 != 0 || h.Size < 0 {
		return bad("unsupported mode or size")
	}
	switch h.Typeflag {
	case tar.TypeDir, tar.TypeSymlink:
		if h.Size != 0 {
			return bad("non-regular entry has a body")
		}
	case tar.TypeReg:
	default:
		return bad("unsupported entry type")
	}
	if h.Typeflag != tar.TypeSymlink && h.Linkname != "" {
		return bad("unexpected link target")
	}
	return Entry{Path: h.Name, Kind: h.Typeflag, Mode: h.Mode, ModTime: h.ModTime, Size: h.Size, Link: h.Linkname, Included: true}, nil
}

// archive/tar hides PAX headers and may return EOF after an orphan header.
// Only count zero padding and zero footer blocks as an actual end marker.
type tarStream struct {
	r        io.Reader
	n        int64
	inHeader bool
	nonzero  bool
}

func (s *tarStream) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.n += int64(n)
	if s.inHeader && !s.nonzero {
		for _, b := range p[:n] {
			if b != 0 {
				s.nonzero = true
				break
			}
		}
	}
	return n, err
}

type countReader struct {
	r io.Reader
	n int64
}

func (r *countReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

type cancelReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
