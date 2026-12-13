package snapshot

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
)

type StaleGitState struct {
	Head        string
	CommittedAt time.Time
}

// CheckStaleGit never rereads the repository configuration in a worktree command.
func CheckStaleGit(ctx context.Context, source string, cutoff time.Time) (StaleGitState, string, error) {
	if err := ctx.Err(); err != nil {
		return StaleGitState{}, "", err
	}
	state, status, err := checkStaleGit(ctx, source, cutoff)
	if ctx.Err() != nil {
		return StaleGitState{}, "", ctx.Err()
	}
	if errors.Is(err, exec.ErrNotFound) {
		return StaleGitState{}, "", exec.ErrNotFound
	}
	if err != nil {
		return state, "git_unreadable", err
	}
	return state, status, nil
}

func checkStaleGit(ctx context.Context, source string, cutoff time.Time) (state StaleGitState, status string, err error) {
	root, err := fsops.OpenDir(source)
	if err != nil {
		return state, "", errors.New("direktori repository Git tidak dapat dibuka")
	}
	defer root.Close()
	meta, err := fsops.OpenDirAt(int(root.Fd()), ".git")
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return state, "not_git", nil
	}
	if err != nil {
		return state, "", errors.New("direktori .git tidak dapat dibuka")
	}
	defer meta.Close()
	fd := int(meta.Fd())
	var stat unix.Stat_t
	if err := unix.Fstatat(fd, "commondir", &stat, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		return state, "not_git", nil
	} else if !errors.Is(err, unix.ENOENT) {
		return state, "", errors.New("metadata .git tidak dapat diperiksa")
	}

	config, configStat, err := staleGitConfig(ctx, fd)
	if err != nil {
		return state, "", err
	}
	probe, err := os.MkdirTemp("", "project-archive-git-")
	if err != nil {
		return state, "", errors.New("direktori probe Git tidak dapat dibuat")
	}
	defer os.RemoveAll(probe)
	if err := os.WriteFile(filepath.Join(probe, "config"), []byte(config), 0600); err != nil {
		return state, "", errors.New("config probe Git tidak dapat dibuat")
	}
	headStat, err := copyStaleGitFile(probe, fd, "HEAD", 4096)
	if err != nil || headStat == nil {
		return state, "", errors.New("file HEAD reguler diperlukan")
	}
	metadata, err := staleGitMetadata(probe, source, fd)
	if err != nil {
		return state, "", err
	}
	if err := staleGitObjectStore(fd); err != nil {
		return state, "", err
	}
	if !sameStaleGitDirs(source, root, meta) || !sameStaleGitFile(fd, "config", &configStat) ||
		!sameStaleGitFile(fd, "HEAD", headStat) || !metadata.unchanged(fd) {
		return state, "", errors.New("repository berubah sebelum probe Git")
	}

	git := func(args ...string) *exec.Cmd {
		cmd := gitSnapshotCommand(ctx, append([]string{
			"--no-pager", "--no-replace-objects", "-C", source,
			"--git-dir=" + probe, "--work-tree=.",
			"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
			"-c", "core.untrackedCache=false", "-c", "core.excludesFile=/dev/null", "-c", "core.attributesFile=/dev/null",
			"-c", "credential.helper=", "-c", "status.renames=false",
		}, args...)...)
		cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL=", "GIT_ATTR_NOSYSTEM=1", "GIT_CONFIG_COUNT=0")
		return cmd
	}
	var remote gitOutputCount
	cmd := git("remote")
	cmd.Stdout = &remote
	if err := cmd.Run(); err != nil {
		return state, "", staleGitProbeError(err, "remote Git tidak dapat diperiksa")
	}
	if remote == 0 {
		return state, "no_remote", nil
	}
	readHead := func() (string, error) {
		out, err := git("rev-parse", "--verify", "HEAD").Output()
		if err != nil {
			return "", staleGitProbeError(err, "HEAD Git tidak dapat dibaca")
		}
		head := strings.TrimSpace(string(out))
		if len(head) != 40 && len(head) != 64 || strings.ContainsFunc(head, func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
		}) {
			return "", errors.New("hash HEAD Git tidak valid")
		}
		return head, nil
	}
	state.Head, err = readHead()
	if err != nil {
		return state, "", err
	}
	out, err := git("show", "-s", "--format=%ct", "--no-show-signature", "--no-ext-diff", "--no-textconv", state.Head, "--").Output()
	if err != nil {
		return state, "", staleGitProbeError(err, "timestamp commit HEAD tidak dapat dibaca")
	}
	committed, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return state, "", errors.New("timestamp commit HEAD tidak valid")
	}
	state.CommittedAt = time.Unix(committed, 0).UTC()

	blocked := false
	if err := readGitRecords(ctx, git("ls-files", "-v", "--cached", "--stage", "-z"), func(record string) error {
		info, tracked, ok := strings.Cut(record, "\t")
		if !ok || len(info) < 9 || info[1] != ' ' || info[8] != ' ' || !validSnapshotPath(tracked) {
			return errors.New("entri index Git tidak valid")
		}
		tag, mode := info[0], info[2:8]
		if mode == "160000" || tag == 'S' || tag >= 'a' && tag <= 'z' {
			blocked = true
		}
		return nil
	}); err != nil {
		return state, "", staleGitProbeError(err, "index Git tidak dapat diperiksa")
	}
	if blocked {
		return state, "blocked", nil
	}

	var changes gitOutputCount
	cmd = git("status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=all")
	cmd.Stdout = &changes
	var diagnostics gitOutputCount
	cmd.Stderr = &diagnostics
	if err := cmd.Run(); err != nil {
		return state, "", staleGitProbeError(err, "status working tree Git tidak dapat diperiksa")
	}
	if diagnostics != 0 {
		return state, "", errors.New("Git melaporkan working tree tidak dapat diperiksa dengan tuntas")
	}
	if err := staleGitObjectStore(fd); err != nil {
		return state, "", err
	}
	if head, err := readHead(); err != nil {
		return state, "", err
	} else if head != state.Head || !sameStaleGitDirs(source, root, meta) ||
		!sameStaleGitFile(fd, "config", &configStat) || !sameStaleGitFile(fd, "HEAD", headStat) || !metadata.unchanged(fd) {
		return state, "", errors.New("repository berubah selama probe Git")
	}
	if changes != 0 {
		return state, "dirty", nil
	}
	if committed >= cutoff.Unix() {
		return state, "recent_commit", nil
	}
	return state, "candidate", nil
}

var staleGitComparison = regexp.MustCompile(`^(core\.(repositoryformatversion|filemode|ignorecase|symlinks|autocrlf|eol|precomposeunicode)|extensions\.(objectformat|refstorage))$`)

// The private config retains only the object format and worktree comparison
// settings. Git's parser never emits URL, include, or helper values.
func staleGitConfig(ctx context.Context, fd int) (string, unix.Stat_t, error) {
	f, st, err := openStaleGitFile(fd, "config")
	if err != nil {
		return "", st, errors.New("config .git reguler diperlukan")
	}
	defer f.Close()
	const maxConfig = 1 << 20
	if st.Size > maxConfig {
		return "", st, errors.New("config Git melebihi batas probe")
	}
	parse := func(args ...string) *exec.Cmd {
		cmd := gitSnapshotCommand(ctx, append([]string{"--no-pager", "config", "--no-includes", "--file", "-", "--null"}, args...)...)
		cmd.Dir = "/"
		cmd.Stdin = io.LimitReader(f, maxConfig+1)
		return cmd
	}
	hasRemote, hasComparison := false, false
	var unsupported error
	if err := readGitRecords(ctx, parse("--name-only", "--list"), func(key string) error {
		key = strings.ToLower(key)
		switch {
		case strings.HasPrefix(key, "include."), strings.HasPrefix(key, "includeif."):
			unsupported = errors.New("include config Git tidak didukung")
		case key == "core.worktree", key == "extensions.worktreeconfig":
			unsupported = errors.New("working tree Git dengan lokasi atau config khusus tidak didukung")
		case key == "extensions.partialclone", strings.HasPrefix(key, "remote.") && (strings.HasSuffix(key, ".promisor") || strings.HasSuffix(key, ".partialclonefilter")):
			unsupported = errors.New("partial clone Git tidak didukung")
		case strings.HasPrefix(key, "filter."):
			unsupported = errors.New("filter eksternal Git tidak didukung")
		case key == "core.attributesfile", key == "core.excludesfile":
			unsupported = errors.New("file atribut atau exclude eksternal Git tidak didukung")
		case staleGitComparison.MatchString(key):
			hasComparison = true
		case strings.HasPrefix(key, "extensions.") && key != "extensions.noop" && key != "extensions.preciousobjects":
			unsupported = errors.New("ekstensi config Git tidak didukung")
		case strings.HasPrefix(key, "remote."):
			namespaced := strings.TrimPrefix(key, "remote.")
			hasRemote = hasRemote || strings.LastIndexByte(namespaced, '.') > 0 && namespaced[0] != '/'
		}
		return unsupported
	}); err != nil {
		if unsupported != nil {
			return "", st, unsupported
		}
		return "", st, staleGitProbeError(err, "config Git tidak dapat diproses")
	}
	var safe strings.Builder
	if hasRemote {
		safe.WriteString("[remote \"present\"]\n\ttagOpt = --no-tags\n")
	}
	if hasComparison {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", st, errors.New("config Git tidak dapat dibaca ulang")
		}
		if err := readGitRecords(ctx, parse("--get-regexp", staleGitComparison.String()), func(record string) error {
			key, value, ok := strings.Cut(record, "\n")
			if !ok {
				key, value = record, "true"
			}
			if !staleGitComparison.MatchString(key) {
				return errors.New("pengaturan perbandingan Git tidak valid")
			}
			section, name, _ := strings.Cut(key, ".")
			value = strings.ToLower(value)
			switch value {
			case "true", "false", "yes", "no", "on", "off", "input", "lf", "crlf", "native", "sha1", "sha256", "files", "reftable", "0", "1", "":
			default:
				return errors.New("nilai config Git tidak didukung")
			}
			// The regexp admits only literal setting names; the value has no config syntax.
			safe.WriteString("[" + section + "]\n\t" + name + " = " + value + "\n")
			return nil
		}); err != nil {
			return "", st, staleGitProbeError(err, "pengaturan perbandingan Git tidak dapat dibaca")
		}
	}
	return safe.String(), st, nil
}

type staleGitMeta struct {
	index, info, exclude, attributes *unix.Stat_t
}

func (m staleGitMeta) unchanged(fd int) bool {
	if !sameStaleGitFile(fd, "index", m.index) || !sameStaleGitFile(fd, "info", m.info) {
		return false
	}
	if m.info == nil {
		return true
	}
	info, err := fsops.OpenDirAt(fd, "info")
	if err != nil {
		return false
	}
	defer info.Close()
	return sameStaleGitFile(int(info.Fd()), "exclude", m.exclude) && sameStaleGitFile(int(info.Fd()), "attributes", m.attributes)
}

func staleGitMetadata(probe, source string, fd int) (m staleGitMeta, err error) {
	// Only data entries are exposed to Git. Neither config nor remotes from the
	// live .git directory are reachable through the probe's config lookup.
	for _, entry := range []struct {
		name     string
		kind     uint32
		required bool
	}{
		{"objects", unix.S_IFDIR, true},
		{"refs", unix.S_IFDIR, false}, {"reftable", unix.S_IFDIR, false},
		{"packed-refs", unix.S_IFREG, false}, {"index", unix.S_IFREG, false},
		{"shallow", unix.S_IFREG, false},
	} {
		var st unix.Stat_t
		err := unix.Fstatat(fd, entry.name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if !entry.required && errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil || uint32(st.Mode)&unix.S_IFMT != entry.kind {
			return m, errors.New("struktur metadata .git tidak didukung")
		}
		if entry.name == "index" {
			m.index = &st
		}
		if err := os.Symlink(filepath.Join(source, ".git", entry.name), filepath.Join(probe, entry.name)); err != nil {
			return m, errors.New("metadata probe Git tidak dapat disiapkan")
		}
	}
	info, err := fsops.OpenDirAt(fd, "info")
	if errors.Is(err, unix.ENOENT) {
		return m, nil
	}
	if err != nil {
		return m, errors.New("direktori .git/info tidak dapat dibuka")
	}
	defer info.Close()
	var infoStat unix.Stat_t
	if err := unix.Fstat(int(info.Fd()), &infoStat); err != nil {
		return m, errors.New("status direktori .git/info tidak dapat dibaca")
	}
	m.info = &infoStat
	infoPath := filepath.Join(probe, "info")
	if err := os.Mkdir(infoPath, 0700); err != nil {
		return m, errors.New("metadata probe Git tidak dapat disiapkan")
	}
	m.exclude, err = copyStaleGitFile(infoPath, int(info.Fd()), "exclude", 1<<20)
	if err == nil {
		m.attributes, err = copyStaleGitFile(infoPath, int(info.Fd()), "attributes", 1<<20)
	}
	if err != nil {
		return m, errors.New("aturan exclude atau atribut .git berubah atau tidak dapat dibaca")
	}
	return m, nil
}

func staleGitObjectStore(metaFD int) error {
	objects, err := fsops.OpenDirAt(metaFD, "objects")
	if err != nil {
		return errors.New("direktori objek Git tidak dapat dibuka")
	}
	defer objects.Close()
	info, err := fsops.OpenDirAt(int(objects.Fd()), "info")
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return errors.New("direktori info objek Git tidak dapat dibuka")
	}
	defer info.Close()
	for _, name := range []string{"alternates", "http-alternates"} {
		if !sameStaleGitFile(int(info.Fd()), name, nil) {
			return errors.New("penyimpanan objek Git eksternal tidak didukung")
		}
	}
	return nil
}

func copyStaleGitFile(dir string, fd int, name string, maxSize int64) (*unix.Stat_t, error) {
	f, st, err := openStaleGitFile(fd, name)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dest, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	size, copyErr := io.Copy(dest, io.LimitReader(f, maxSize+1))
	closeErr := dest.Close()
	if copyErr != nil || closeErr != nil || size > maxSize || !sameStaleGitFile(fd, name, &st) {
		return nil, errors.New("metadata Git berubah atau tidak dapat disalin dalam batas probe")
	}
	return &st, nil
}

func openStaleGitFile(dirFD int, name string) (*os.File, unix.Stat_t, error) {
	var st unix.Stat_t
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, st, err
	}
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, st, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, st, unix.EINVAL
	}
	return os.NewFile(uintptr(fd), name), st, nil
}

func sameStaleGitFile(dirFD int, name string, before *unix.Stat_t) bool {
	var st unix.Stat_t
	err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if before == nil {
		return errors.Is(err, unix.ENOENT)
	}
	return err == nil && sameSnapshotStat(before, &st)
}

func sameStaleGitDirs(source string, root, meta *os.File) bool {
	current, err := fsops.OpenDir(source)
	if err != nil {
		return false
	}
	defer current.Close()
	currentMeta, err := fsops.OpenDirAt(int(current.Fd()), ".git")
	if err != nil {
		return false
	}
	defer currentMeta.Close()
	return sameStaleGitDir(root, current) && sameStaleGitDir(meta, currentMeta)
}

func sameStaleGitDir(a, b *os.File) bool {
	x, err := a.Stat()
	y, otherErr := b.Stat()
	return err == nil && otherErr == nil && os.SameFile(x, y)
}

func staleGitProbeError(err error, message string) error {
	if errors.Is(err, exec.ErrNotFound) {
		return exec.ErrNotFound
	}
	return errors.New(message)
}

type gitOutputCount int64

func (n *gitOutputCount) Write(p []byte) (int, error) {
	*n += gitOutputCount(len(p))
	return io.Discard.Write(p)
}
