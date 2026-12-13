package snapshot

import (
	"archive/tar"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
)

type Tree struct {
	Entries                           []Entry
	SourceBytes, PackBytes, FreeBytes int64
	Excluded, Warnings                []string
	DeleteBlockers                    []string
	Findings                          []Finding
	Dev, Ino                          uint64
	FullDigest, PackDigest            string
	SelectionDigest                   string
}

type Entry struct {
	Path     string
	Kind     byte
	Mode     int64
	ModTime  time.Time
	Size     int64
	Link     string
	Hash     string
	Included bool
	Dev, Ino uint64

	captured   bool
	ctime      unix.Timespec
	sourceLink string
}

// SourceLink returns the on-disk target, before projection into the snapshot.
func (e *Entry) SourceLink() string {
	if e.sourceLink != "" {
		return e.sourceLink
	}
	return e.Link
}

func Scan(ctx context.Context, abs string, rules []string, full bool) (*Tree, error) {
	return ScanWithPolicy(ctx, abs, rules, nil, full)
}

func ScanWithPolicy(ctx context.Context, abs string, exclusions, alwaysKeep []string, full bool) (*Tree, error) {
	return scanPinned(ctx, abs, nil, filepath.Base(abs), exclusions, alwaysKeep, full, fsops.MountsUnder)
}

func ScanAt(ctx context.Context, abs string, parent *os.File, name string, rules []string, full bool) (*Tree, error) {
	return ScanAtWithPolicy(ctx, abs, parent, name, rules, nil, full)
}

func ScanAtWithPolicy(ctx context.Context, abs string, parent *os.File, name string, exclusions, alwaysKeep []string, full bool) (*Tree, error) {
	if parent == nil || name != filepath.Base(abs) {
		return nil, ErrSourceChanged
	}
	return scanPinned(ctx, abs, parent, name, exclusions, alwaysKeep, full, fsops.MountsUnder)
}

func scanPinned(ctx context.Context, abs string, parent *os.File, rootName string, exclusions, alwaysKeep []string, full bool, mountsUnder func(string) (bool, error)) (*Tree, error) {
	return scanProjected(ctx, abs, parent, rootName, exclusions, alwaysKeep, full, mountsUnder, abs)
}

// ScanMoved rechecks a quarantined source using its path before the rename.
func ScanMoved(ctx context.Context, abs string, parent *os.File, name, original string, exclusions, alwaysKeep []string) (*Tree, error) {
	if parent == nil || name != filepath.Base(abs) || !filepath.IsAbs(original) || filepath.Clean(original) != original || original == "/" {
		return nil, ErrSourceChanged
	}
	return scanProjected(ctx, abs, parent, name, exclusions, alwaysKeep, true, fsops.MountsUnder, original)
}

func ScanLegacy(ctx context.Context, abs string, parent *os.File, name, original string, exclusions, alwaysKeep []string) (*Tree, error) {
	if parent == nil || name != filepath.Base(abs) || !filepath.IsAbs(original) || filepath.Clean(original) != original || original == "/" {
		return nil, ErrSourceChanged
	}
	return scanProjected(ctx, abs, parent, name, exclusions, alwaysKeep, false, fsops.MountsUnder, original)
}

func scanProjected(ctx context.Context, abs string, parent *os.File, rootName string, exclusions, alwaysKeep []string, full bool, mountsUnder func(string) (bool, error), original string) (*Tree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(abs) || filepath.Clean(abs) != abs || abs == "/" {
		return nil, fmt.Errorf("source_invalid: pilih direktori absolut, bukan root filesystem")
	}
	literal, err := parsePolicyPaths(exclusions, "exclusion_invalid")
	if err != nil {
		return nil, err
	}
	keep, err := parsePolicyPaths(alwaysKeep, "always_keep_invalid")
	if err != nil {
		return nil, err
	}

	if parent == nil {
		var err error
		parent, err = fsops.OpenDir(filepath.Dir(abs))
		if err != nil {
			return nil, fmt.Errorf("source_unavailable: %w", err)
		}
		defer parent.Close()
	}
	parentFD := int(parent.Fd())
	root, err := fsops.OpenDirAt(parentFD, rootName)
	if err != nil {
		return nil, fmt.Errorf("source_unavailable: %w", err)
	}
	defer root.Close()
	rootFD := int(root.Fd())
	var parentStat, rootStat unix.Stat_t
	if err := unix.Fstat(parentFD, &parentStat); err != nil {
		return nil, scanReadError(".", err)
	}
	if err := unix.Fstat(rootFD, &rootStat); err != nil {
		return nil, scanReadError(".", err)
	}
	if rootStat.Dev != parentStat.Dev {
		return nil, mountBlocker(".")
	}
	checkMounts := func() error {
		mounted, err := mountsUnder(abs)
		if err != nil {
			return fmt.Errorf("source_mount: tidak dapat memeriksa mount: %w", err)
		}
		if mounted {
			return mountBlocker(".")
		}
		return nil
	}
	if err := checkMounts(); err != nil {
		return nil, err
	}
	if err := ensureOwnGitRoot(ctx, abs, parentFD, rootFD); err != nil {
		return nil, err
	}

	s := scanner{ctx: ctx, full: full, tree: Tree{Dev: uint64(rootStat.Dev), Ino: rootStat.Ino}}
	if full {
		s.hasher = sha256.New()
		s.buf = make([]byte, 128*1024)
	}
	if rootStat.Mode&(unix.S_ISUID|unix.S_ISGID|unix.S_ISVTX) != 0 {
		return nil, fmt.Errorf("source_unsupported: mode khusus pada root")
	}
	if err := s.walkDir(root, ".", &rootStat, ""); err != nil {
		return nil, err
	}
	slices.SortFunc(s.tree.Entries, func(a, b Entry) int { return snapshotPathCompare(a.Path, b.Path) })
	protected, err := snapshotGitProtection(ctx, abs, rootFD, s.tree.Entries, s.gitRoots)
	if err != nil {
		return nil, err
	}
	if err := s.applyPolicy(literal, keep, protected, detectArtifacts(s.tree.Entries)); err != nil {
		return nil, err
	}
	if err := projectAbsoluteLinks(s.tree.Entries, original); err != nil {
		return nil, err
	}
	if slices.ContainsFunc(s.tree.Entries, func(e Entry) bool { return e.Included && e.Kind == tar.TypeSymlink }) {
		s.tree.Warnings, err = validateLinkView(s.tree.Entries, true, nil)
	}
	if err != nil {
		return nil, err
	}
	if err := checkMounts(); err != nil {
		return nil, err
	}
	// Verify the original public name, not just the pinned parent descriptor.
	public, err := fsops.OpenDir(abs)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSourceChanged, err)
	}
	defer public.Close()
	if err := checkFDStat(int(public.Fd()), ".", &rootStat); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if full {
		s.tree.FullDigest = digestEntries(s.tree.Entries, false, true)
		s.tree.PackDigest = Digest(s.tree.Entries, true)
		slices.Sort(s.tree.DeleteBlockers)
	}
	slices.Sort(s.tree.Warnings)
	return &s.tree, nil
}

type scanner struct {
	ctx      context.Context
	full     bool
	tree     Tree
	gitRoots []string
	hasher   hash.Hash
	buf      []byte
}

func (s *scanner) walkDir(dir *os.File, rel string, st *unix.Stat_t, gitRoot string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	fd := int(dir.Fd())
	s.tree.Entries = append(s.tree.Entries, entryFromStat(rel, st))
	if s.full {
		s.checkMetadata(rel, fd, -1, "")
	}
	for {
		names, err := dir.Readdirnames(256)
		for _, name := range names {
			if err := s.walkAt(fd, joinSnapshotPath(rel, name), name, gitRoot); err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return scanReadError(rel, err)
		}
	}
	return checkFDStat(fd, rel, st)
}

func (s *scanner) walkAt(fd int, rel, name, gitRoot string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if !validSnapshotPath(rel) {
		return fmt.Errorf("source_unsupported: nama path tidak valid %q", rel)
	}
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return scanReadError(rel, err)
	}
	if uint64(st.Dev) != s.tree.Dev {
		return mountBlocker(rel)
	}
	if st.Mode&(unix.S_ISUID|unix.S_ISGID|unix.S_ISVTX) != 0 {
		return fmt.Errorf("source_unsupported: mode khusus pada %q", rel)
	}
	entry := entryFromStat(rel, &st)
	if gitRoot == "" && strings.EqualFold(name, ".git") {
		if name != ".git" || entry.Kind != tar.TypeDir {
			return gitExternal(rel, "direktori .git mandiri diperlukan")
		}
		gitRoot = rel
		s.gitRoots = append(s.gitRoots, rel)
	}
	if gitRoot != "" && rel != gitRoot {
		gitPath := strings.ToLower(rel[len(gitRoot)+1:])
		if entry.Kind == tar.TypeSymlink {
			return gitExternal(rel, "symlink metadata Git tidak didukung")
		}
		switch gitPath {
		case "commondir", "objects/info/alternates", "objects/info/http-alternates":
			return gitExternal(rel, "metadata Git merujuk ke luar snapshot")
		}
		if strings.HasPrefix(gitPath, "objects/pack/") && strings.HasSuffix(gitPath, ".promisor") {
			return gitExternal(rel, "partial clone Git tidak didukung")
		}
	}
	switch entry.Kind {
	case tar.TypeDir:
		dir, err := fsops.OpenDirAt(fd, name)
		if err != nil {
			return scanReadError(rel, err)
		}
		defer dir.Close()
		if err := checkFDStat(int(dir.Fd()), rel, &st); err != nil {
			return err
		}
		if err := s.walkDir(dir, rel, &st, gitRoot); err != nil {
			return err
		}
	case tar.TypeReg:
		if st.Size < 0 || !addSnapshotBytes(&s.tree.SourceBytes, st.Size) ||
			(st.Nlink == 1 && (st.Blocks < 0 || st.Blocks > math.MaxInt64/512 || !addSnapshotBytes(&s.tree.FreeBytes, st.Blocks*512))) {
			return fmt.Errorf("source_unsupported: ukuran sumber di luar jangkauan")
		}
		if s.full {
			sum, err := s.hashRegular(fd, name, rel, &st)
			if err != nil {
				return err
			}
			entry.Hash = sum
		}
	case tar.TypeSymlink:
		link, err := readSnapshotLink(fd, name)
		if err != nil {
			return scanReadError(rel, err)
		}
		entry.Link = link
		if s.full {
			s.checkMetadata(rel, -1, fd, name)
		}
	default:
		return fmt.Errorf("source_unsupported: tipe entri tidak dapat disimpan %q", rel)
	}
	var after unix.Stat_t
	if err := unix.Fstatat(fd, name, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return scanReadError(rel, err)
	}
	if !sameSnapshotStat(&st, &after) {
		return sourceChanged(rel)
	}
	if entry.Kind != tar.TypeDir {
		s.tree.Entries = append(s.tree.Entries, entry)
	}
	return nil
}

func (s *scanner) hashRegular(parent int, name, rel string, st *unix.Stat_t) (string, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", scanReadError(rel, err)
	}
	defer unix.Close(fd)
	if err := checkFDStat(fd, rel, st); err != nil {
		return "", err
	}
	s.checkMetadata(rel, fd, -1, "")
	s.hasher.Reset()
	var total int64
	for {
		if err := s.ctx.Err(); err != nil {
			return "", err
		}
		n, err := unix.Read(fd, s.buf)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return "", scanReadError(rel, err)
		}
		if n == 0 {
			break
		}
		if int64(n) > st.Size-total {
			return "", sourceChanged(rel)
		}
		total += int64(n)
		_, _ = s.hasher.Write(s.buf[:n])
	}
	if total != st.Size {
		return "", sourceChanged(rel)
	}
	if err := checkFDStat(fd, rel, st); err != nil {
		return "", err
	}
	var sum [sha256.Size]byte
	return hex.EncodeToString(s.hasher.Sum(sum[:0])), nil
}

func (s *scanner) checkMetadata(rel string, fd, parent int, name string) {
	present, err := hasUnsnapshotMetadata(fd, parent, name)
	switch {
	case err != nil:
		s.tree.DeleteBlockers = append(s.tree.DeleteBlockers, fmt.Sprintf("source_metadata: ACL/xattr tidak dapat diperiksa pada %q: %v", rel, err))
	case present:
		s.tree.DeleteBlockers = append(s.tree.DeleteBlockers, fmt.Sprintf("source_metadata: ACL/xattr tidak tersimpan pada %q", rel))
	}
}

func snapshotPathCompare(a, b string) int {
	if a == "." && b != "." {
		return -1
	}
	if b == "." && a != "." {
		return 1
	}
	return cmp.Compare(a, b)
}

func joinSnapshotPath(parent, name string) string {
	if parent == "." {
		return name
	}
	return parent + "/" + name
}

func addSnapshotBytes(total *int64, n int64) bool {
	if n > math.MaxInt64-*total {
		return false
	}
	*total += n
	return true
}

func mountBlocker(rel string) error {
	return fmt.Errorf("source_mount: mount point pada atau di bawah %q", rel)
}

func scanReadError(rel string, err error) error {
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return sourceChanged(rel)
	}
	return fmt.Errorf("source_unreadable: %q: %w", rel, err)
}

func sourceChanged(rel string) error {
	return fmt.Errorf("%w: %q berubah saat dibaca", ErrSourceChanged, rel)
}

func checkFDStat(fd int, rel string, expected *unix.Stat_t) error {
	var now unix.Stat_t
	if err := unix.Fstat(fd, &now); err != nil {
		return scanReadError(rel, err)
	}
	if !sameSnapshotStat(expected, &now) {
		return sourceChanged(rel)
	}
	return nil
}

func sameSnapshotStat(a, b *unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Size == b.Size &&
		a.Mtim == b.Mtim && a.Ctim == b.Ctim && a.Nlink == b.Nlink && a.Uid == b.Uid && a.Gid == b.Gid
}

func entryFromStat(rel string, st *unix.Stat_t) Entry {
	e := Entry{Path: rel, Mode: int64(st.Mode & 0777), ModTime: time.Unix(st.Mtim.Sec, st.Mtim.Nsec).UTC(),
		Dev: uint64(st.Dev), Ino: st.Ino, captured: true, ctime: st.Ctim}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		e.Kind = tar.TypeDir
	case unix.S_IFREG:
		e.Kind, e.Size = tar.TypeReg, st.Size
	case unix.S_IFLNK:
		e.Kind = tar.TypeSymlink
	}
	return e
}

func matchesEntry(e Entry, st *unix.Stat_t) bool {
	got := entryFromStat(e.Path, st)
	return e.Dev == got.Dev && e.Ino == got.Ino && e.Kind == got.Kind && e.Mode == got.Mode &&
		e.Size == got.Size && e.ModTime.Equal(got.ModTime) && st.Mode&(unix.S_ISUID|unix.S_ISGID|unix.S_ISVTX) == 0 &&
		(!e.captured || e.ctime == got.ctime)
}

func readSnapshotLink(fd int, name string) (string, error) {
	var initial [256]byte
	buf := initial[:]
	for {
		n, err := unix.Readlinkat(fd, name, buf)
		if err != nil {
			return "", err
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
		buf = make([]byte, len(buf)*2)
	}
}

// Digest excludes source identity and other metadata not serialized in the tar.
func Digest(entries []Entry, onlyIncluded bool) string {
	return digestEntries(entries, onlyIncluded, false)
}

func digestEntries(entries []Entry, onlyIncluded, rawLinks bool) string {
	byPath := func(a, b Entry) int { return cmp.Compare(a.Path, b.Path) }
	if !slices.IsSortedFunc(entries, byPath) {
		entries = slices.Clone(entries)
		slices.SortFunc(entries, byPath)
	}
	h := sha256.New()
	var buf [8]byte
	number := func(n int64) {
		binary.BigEndian.PutUint64(buf[:], uint64(n))
		_, _ = h.Write(buf[:])
	}
	field := func(s string) {
		number(int64(len(s)))
		_, _ = io.WriteString(h, s)
	}
	for _, e := range entries {
		if onlyIncluded && !e.Included {
			continue
		}
		field(e.Path)
		number(int64(e.Kind))
		number(e.Mode)
		number(e.ModTime.Unix())
		number(int64(e.ModTime.Nanosecond()))
		number(e.Size)
		link := e.Link
		if rawLinks {
			link = e.SourceLink()
		}
		field(link)
		field(e.Hash)
	}
	var sum [sha256.Size]byte
	return hex.EncodeToString(h.Sum(sum[:0]))
}
