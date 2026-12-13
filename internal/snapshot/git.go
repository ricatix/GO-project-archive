package snapshot

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
)

func gitExternal(rel, reason string) error {
	return fmt.Errorf("git_external_metadata: %q: %s", rel, reason)
}

func ensureOwnGitRoot(ctx context.Context, abs string, parentFD, rootFD int) error {
	for part := range strings.SplitSeq(abs, "/") {
		if strings.EqualFold(part, ".git") {
			return gitExternal(".", "subdirektori metadata Git bukan sumber mandiri")
		}
	}
	var st unix.Stat_t
	err := unix.Fstatat(rootFD, ".git", &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return gitExternal(".git", "direktori .git mandiri diperlukan")
		}
		return nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return scanReadError(".git", err)
	}
	// Walk upward from the pinned source parent without following symbolic links.
	fd := parentFD
	defer func() {
		if fd != parentFD {
			_ = unix.Close(fd)
		}
	}()
	for ancestor := filepath.Dir(abs); ; ancestor = filepath.Dir(ancestor) {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := unix.Fstatat(fd, ".git", &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			return gitExternal(".", "sumber berada di dalam repository induk; pilih root repository")
		}
		if !errors.Is(err, unix.ENOENT) {
			return scanReadError(".git", err)
		}
		if ancestor == "/" {
			return nil
		}
		next, err := unix.Openat(fd, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return scanReadError("..", err)
		}
		if fd != parentFD {
			_ = unix.Close(fd)
		}
		fd = next
	}
}

func snapshotGitProtection(ctx context.Context, abs string, rootFD int, entries []Entry, roots []string) (map[string]struct{}, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	gitRoots := make(map[string]struct{}, len(roots))
	protected := make(map[string]struct{})
	protect := func(name string) {
		for ; name != "."; name = path.Dir(name) {
			if _, ok := protected[name]; ok {
				break
			}
			protected[name] = struct{}{}
		}
	}
	for _, gitRoot := range roots {
		gitRoots[gitRoot] = struct{}{}
		protect(gitRoot)
	}
	for _, e := range entries {
		if parent, _, ok := strings.Cut(e.Path, "/.git/"); ok {
			if _, ok := gitRoots[parent+"/.git"]; ok {
				protected[e.Path] = struct{}{}
			}
		} else if strings.HasPrefix(e.Path, ".git/") {
			if _, ok := gitRoots[".git"]; ok {
				protected[e.Path] = struct{}{}
			}
		}
	}
	for _, gitRoot := range roots {
		rel := path.Dir(gitRoot)
		if err := inspectGit(ctx, abs, rootFD, rel, entries, protect); err != nil {
			return nil, err
		}
	}
	return protected, nil
}

func inspectGit(ctx context.Context, abs string, rootFD int, rel string, entries []Entry, protect func(string)) error {
	fd := rootFD
	if rel != "." {
		var dir *os.File
		for part := range strings.SplitSeq(rel, "/") {
			next, err := fsops.OpenDirAt(fd, part)
			if dir != nil {
				_ = dir.Close()
			}
			if err != nil {
				return scanReadError(rel, err)
			}
			dir, fd = next, int(next.Fd())
		}
		defer dir.Close()
	}
	dotGit := joinSnapshotPath(rel, ".git")
	meta, err := fsops.OpenDirAt(fd, ".git")
	if err != nil {
		return scanReadError(dotGit, err)
	}
	defer meta.Close()
	metaFD := int(meta.Fd())
	check := func(fd int, name string) error {
		idx, ok := findSnapshotEntry(entries, name)
		var stat unix.Stat_t
		if !ok || unix.Fstat(fd, &stat) != nil || !matchesEntry(entries[idx], &stat) {
			return sourceChanged(name)
		}
		return nil
	}
	if err := check(fd, rel); err != nil {
		return err
	}
	if err := check(metaFD, dotGit); err != nil {
		return err
	}
	if err := checkGitConfig(ctx, metaFD, dotGit, entries, check); err != nil {
		return err
	}

	work := filepath.Join(abs, filepath.FromSlash(rel))
	checkPublicRepo := func() error {
		published, err := fsops.OpenDir(work)
		if err != nil {
			return sourceChanged(rel)
		}
		defer published.Close()
		return check(int(published.Fd()), rel)
	}
	if err := checkPublicRepo(); err != nil {
		return err
	}
	cmd := gitSnapshotCommand(ctx, "-C", work, "--git-dir=.git", "--work-tree=.", "-c", "core.fsmonitor=false", "ls-files", "-z", "--cached", "--stage")
	if err := readGitRecords(ctx, cmd, func(record string) error {
		info, name, ok := strings.Cut(record, "\t")
		mode, _, _ := strings.Cut(info, " ")
		if !ok || !validSnapshotPath(name) {
			return gitExternal(rel, "path tracked Git tidak valid")
		}
		switch mode {
		case "160000":
			return gitExternal(joinSnapshotPath(rel, name), "submodule/gitlink tidak didukung")
		case "100644", "100755", "120000":
			return protectGitPath(fd, rel, name, entries, protect)
		default:
			return gitExternal(rel, "mode index Git tidak didukung")
		}
	}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("git_index: %q: %w", rel, err)
	}
	if err := checkPublicRepo(); err != nil {
		return err
	}
	if err := check(metaFD, dotGit); err != nil {
		return err
	}
	// Config and index contents can change without modifying the .git directory.
	for _, name := range []string{"config", "index"} {
		rel := joinSnapshotPath(dotGit, name)
		idx, existed := findSnapshotEntry(entries, rel)
		var current unix.Stat_t
		err := unix.Fstatat(metaFD, name, &current, unix.AT_SYMLINK_NOFOLLOW)
		if !existed && errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return scanReadError(rel, err)
		}
		if !existed || !matchesEntry(entries[idx], &current) {
			return sourceChanged(rel)
		}
	}
	return nil
}

func protectGitPath(rootFD int, repo, tracked string, entries []Entry, protect func(string)) error {
	full := joinSnapshotPath(repo, tracked)
	protect(full)
	if _, ok := findSnapshotEntry(entries, full); ok {
		return nil
	}
	// The index spelling can differ from the directory entry on a case- or
	// normalization-insensitive filesystem. Confirm aliases by device and inode.
	fd, parent := rootFD, repo
	var dir *os.File
	defer func() {
		if dir != nil {
			_ = dir.Close()
		}
	}()
	for part := range strings.SplitSeq(tracked, "/") {
		name := joinSnapshotPath(parent, part)
		idx, exact := findSnapshotEntry(entries, name)
		var st unix.Stat_t
		if !exact {
			if err := unix.Fstatat(fd, part, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if errors.Is(err, unix.ENOENT) {
					return nil // A tracked file can be absent in the working tree.
				}
				return scanReadError(name, err)
			}
			prefix := joinSnapshotPath(parent, "")
			if parent == "." {
				idx = 1 // Root is first and has no slash prefix on its children.
			} else {
				idx, _ = findSnapshotEntry(entries, prefix)
			}
			found := false
			for i := idx; i < len(entries) && strings.HasPrefix(entries[i].Path, prefix); i++ {
				e := entries[i]
				if strings.ContainsRune(e.Path[len(prefix):], '/') || !matchesEntry(e, &st) {
					continue
				}
				// Multiple hardlink names can share this identity; keep all matches.
				protect(e.Path)
				idx, found = i, true
			}
			if !found {
				return sourceChanged(name)
			}
		}
		e := entries[idx]
		if e.Kind != tar.TypeDir || full == name {
			return nil // Never follow a symlink replacing a tracked parent.
		}
		next, err := fsops.OpenDirAt(fd, path.Base(e.Path))
		if err != nil {
			return scanReadError(e.Path, err)
		}
		if dir != nil {
			_ = dir.Close()
		}
		dir, fd, parent = next, int(next.Fd()), e.Path
		if err := unix.Fstat(fd, &st); err != nil {
			return scanReadError(e.Path, err)
		}
		if !matchesEntry(e, &st) {
			return sourceChanged(e.Path)
		}
	}
	return nil
}

func findSnapshotEntry(entries []Entry, name string) (int, bool) {
	lo, hi := 0, len(entries)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if snapshotPathCompare(entries[mid].Path, name) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, lo < len(entries) && entries[lo].Path == name
}

func checkGitConfig(ctx context.Context, metaFD int, dotGit string, entries []Entry, check func(int, string) error) error {
	rel := joinSnapshotPath(dotGit, "config")
	idx, ok := findSnapshotEntry(entries, rel)
	if !ok {
		return nil
	}
	if entries[idx].Kind != tar.TypeReg {
		return gitExternal(rel, "config Git bukan regular file")
	}
	fd, err := unix.Openat(metaFD, "config", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return scanReadError(rel, err)
	}
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	if err := check(fd, rel); err != nil {
		return err
	}
	cmd := gitSnapshotCommand(ctx, "config", "--no-includes", "--file", "-", "--null", "--name-only", "--list")
	cmd.Stdin = f
	if err := readGitRecords(ctx, cmd, func(key string) error {
		key = strings.ToLower(key)
		switch {
		case key == "include.path", strings.HasPrefix(key, "includeif."):
			return gitExternal(rel, "include config Git tidak didukung")
		case key == "core.worktree", key == "extensions.worktreeconfig":
			return gitExternal(rel, "lokasi working tree khusus tidak didukung")
		case key == "extensions.partialclone", strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".promisor"):
			return gitExternal(rel, "partial clone Git tidak didukung")
		}
		return nil
	}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("git_config: %q: %w", rel, err)
	}
	return check(fd, rel)
}

func gitSnapshotEnv() []string {
	env := os.Environ()
	safe := env[:0]
	for _, setting := range env {
		if !strings.HasPrefix(setting, "GIT_") {
			safe = append(safe, setting)
		}
	}
	return append(safe,
		"GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
}

func gitSnapshotCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = gitSnapshotEnv()
	cmd.Stderr = io.Discard
	return cmd
}

func readGitRecords(ctx context.Context, cmd *exec.Cmd, parse func(string) error) error {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("tidak dapat membaca hasil Git: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("tidak dapat menjalankan Git: %w", err)
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(nil, 1<<20)
	scanner.Split(func(data []byte, eof bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, 0); i >= 0 {
			return i + 1, data[:i], nil
		}
		if eof && len(data) > 0 {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, nil
	})
	for scanner.Scan() {
		if err = parse(scanner.Text()); err != nil {
			break
		}
	}
	if err == nil && scanner.Err() != nil {
		err = fmt.Errorf("hasil Git tidak dapat dibaca: %w", scanner.Err())
	}
	if err != nil {
		_ = stdout.Close()
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if waitErr != nil {
		return fmt.Errorf("perintah Git gagal: %w", waitErr)
	}
	return nil
}
