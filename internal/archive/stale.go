package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
	"project-archive/internal/snapshot"
)

const (
	staleAgeDays     = 90
	staleAge         = staleAgeDays * 24 * time.Hour
	staleChangedCode = "stale_candidate_changed"
)

type staleTarget struct {
	plan PlanResult
	git  snapshot.StaleGitState
}

type staleLocation struct {
	path          string
	git           bool
	device, inode uint64
}

func (s *Service) ScanStale(ctx context.Context) (StaleScan, error) {
	scan, _, err := s.scanStale(ctx, time.Now(), fsops.MountsUnder)
	return scan, err
}

func (s *Service) scanStale(ctx context.Context, now time.Time, mounts func(string) (bool, error)) (StaleScan, []staleTarget, error) {
	empty := StaleScan{AgeDays: staleAgeDays, Items: []StaleCandidate{}}
	root := s.Config.ProjectsRoot
	locations, err := discoverStale(ctx, root, mounts)
	if err != nil {
		return empty, nil, staleDiscoveryError(ctx, err)
	}
	slices.SortFunc(locations, func(a, b staleLocation) int { return strings.Compare(a.path, b.path) })
	items := make([]StaleCandidate, 0, len(locations))
	var targets []staleTarget
	cutoff := staleCutoff(now)
	for _, location := range locations {
		rel, err := filepath.Rel(root, location.path)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			return empty, nil, failed("stale_discovery_failed", "sumber harus berada di dalam projects_root")
		}
		item := StaleCandidate{Source: location.path, SourceRel: filepath.ToSlash(rel), Status: "not_git"}
		switch {
		case !validConfigRel(item.SourceRel):
			item.Status, item.Detail = "blocked", "path relatif tidak dapat disimpan di manifest"
		case !location.git:
			item.Detail = "direktori .git mandiri tidak ditemukan"
		default:
			var target staleTarget
			err := s.inspectStale(ctx, location, cutoff, &item, &target)
			if err != nil {
				return empty, nil, err
			}
			if item.Status == "candidate" {
				targets = append(targets, target)
			}
		}
		items = append(items, item)
	}
	if err := ctx.Err(); err != nil {
		return empty, nil, err
	}
	return StaleScan{AgeDays: empty.AgeDays, Items: items}, targets, nil
}

func staleCutoff(now time.Time) time.Time { return now.Add(-staleAge).Truncate(time.Second) }

func (s *Service) inspectStale(ctx context.Context, location staleLocation, cutoff time.Time, item *StaleCandidate, target *staleTarget) error {
	dir, err := fsops.OpenDir(location.path)
	if err != nil {
		return staleDiscoveryError(ctx, err)
	}
	defer dir.Close()
	if err := matchDirectoryIdentityAt(int(dir.Fd()), ".", location.device, location.inode); err != nil {
		return staleDiscoveryError(ctx, err)
	}
	state, status, err := snapshot.CheckStaleGit(ctx, item.Source, cutoff)
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, exec.ErrNotFound) || (err != nil && status == "") {
		return staleDiscoveryError(ctx, err)
	}
	item.Status = status
	if !state.CommittedAt.IsZero() {
		item.LastCommitAt = &state.CommittedAt
	}
	if status != "candidate" {
		item.Detail = staleGitDetail(status, err)
		return nil
	}
	// Legacy pruning applies to selection, not to data that would be deleted with this source.
	if nested, err := staleNested(ctx, dir, location.device); err != nil {
		return staleDiscoveryError(ctx, err)
	} else if nested != "" {
		item.Status, item.Detail = "blocked", fmt.Sprintf("repositori atau karantina bersarang pada %q; tinjau secara terpisah", nested)
		return nil
	}
	p, err := s.Plan(ctx, item.Source)
	if err != nil {
		return err
	}
	if p.Remote == "" {
		item.Detail = "remote belum dikonfigurasi"
	}
	for _, blocker := range p.Blockers {
		if p.Remote == "" && blocker == item.Detail {
			continue
		}
		item.Status, item.Detail = "blocked", blocker
		return nil
	}
	if p.device != location.device || p.inode != location.inode {
		return staleDiscoveryError(ctx, snapshot.ErrSourceChanged)
	}
	*target = staleTarget{plan: p, git: state}
	return nil
}

func staleGitDetail(status string, err error) string {
	if err != nil {
		return err.Error()
	}
	switch status {
	case "dirty":
		return "working tree memiliki perubahan atau file untracked"
	case "no_remote":
		return "repositori tidak memiliki Git remote"
	case "recent_commit":
		return "commit HEAD belum lebih lama dari 90 hari"
	case "not_git":
		return "direktori .git mandiri tidak ditemukan"
	case "blocked":
		return "metadata Git tidak dapat diarsipkan dengan aman"
	default:
		return "repositori Git tidak dapat diperiksa"
	}
}

func discoverStale(ctx context.Context, root string, mounts func(string) (bool, error)) ([]staleLocation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := fsops.OpenDir(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		return nil, err
	}
	mounted, err := mounts(root)
	if err != nil {
		return nil, err
	}
	if mounted {
		return nil, errors.New("projects_root adalah mount point atau berisi mount point")
	}
	if marker, err := staleGitMarker(dir, uint64(st.Dev)); err != nil {
		return nil, err
	} else if marker != 0 {
		return nil, errors.New("projects_root memiliki .git; gunakan root yang berisi subdirektori proyek")
	}
	var locations []staleLocation
	var walk func(dir *os.File, rel string, st unix.Stat_t) error
	walk = func(dir *os.File, rel string, st unix.Stat_t) error {
		if rel != "" {
			marker, err := staleGitMarker(dir, uint64(st.Dev))
			if err != nil {
				return err
			}
			if marker != 0 {
				locations = append(locations, staleLocation{path: filepath.Join(root, rel), git: marker == unix.S_IFDIR, device: uint64(st.Dev), inode: st.Ino})
				return nil
			}
		}
		before := len(locations)
		err := staleChildren(ctx, dir, rel, uint64(st.Dev), stalePruned, walk)
		if err == nil && rel != "" && !strings.ContainsRune(rel, filepath.Separator) && len(locations) == before {
			locations = append(locations, staleLocation{path: filepath.Join(root, rel)})
		}
		return err
	}
	if err := walk(dir, "", st); err != nil {
		return nil, err
	}
	if err := matchPublicDirectory(root, dir); err != nil {
		return nil, err
	}
	return locations, nil
}

func staleGitMarker(dir *os.File, device uint64) (uint32, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), ".git", &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return 0, nil
		}
		return 0, err
	}
	if uint64(st.Dev) != device {
		return 0, errors.New(".git berada pada filesystem lain")
	}
	return uint32(st.Mode) & unix.S_IFMT, nil
}

func stalePruned(parent, name string) bool {
	if strings.HasPrefix(name, quarantinePrefix) {
		return true
	}
	switch name {
	case "node_modules", "vendor", ".next", "build", "dist", "coverage", "venv", ".venv", "depends":
		return true
	case "codebase":
		return filepath.Base(parent) == "public"
	}
	return false
}

func staleChildren(ctx context.Context, dir *os.File, rel string, device uint64, prune func(string, string) bool, visit func(*os.File, string, unix.Stat_t) error) error {
	fd := int(dir.Fd())
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := dir.Readdirnames(128)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if name == ".git" || (prune != nil && prune(rel, name)) {
				continue
			}
			var st unix.Stat_t
			if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				continue
			}
			path := filepath.Join(rel, name)
			child, err := fsops.OpenDirAt(fd, name)
			if err != nil {
				return err
			}
			var opened unix.Stat_t
			err = unix.Fstat(int(child.Fd()), &opened)
			if err == nil {
				switch {
				case uint64(opened.Dev) != device:
					err = errors.New("direktori berada pada filesystem lain")
				case opened.Dev != st.Dev || opened.Ino != st.Ino:
					err = snapshot.ErrSourceChanged
				default:
					err = visit(child, path, opened)
				}
			}
			child.Close()
			if err != nil {
				return fmt.Errorf("%q: %w", path, err)
			}
		}
	}
}

type staleNestedLocation string

func (p staleNestedLocation) Error() string { return string(p) }

func staleNested(ctx context.Context, dir *os.File, device uint64) (string, error) {
	var walk func(*os.File, string, unix.Stat_t) error
	walk = func(dir *os.File, rel string, _ unix.Stat_t) error {
		if strings.HasPrefix(filepath.Base(rel), quarantinePrefix) {
			return staleNestedLocation(rel)
		}
		marker, err := staleGitMarker(dir, device)
		if err != nil {
			return err
		}
		if marker != 0 {
			return staleNestedLocation(rel)
		}
		return staleChildren(ctx, dir, rel, device, nil, walk)
	}
	err := staleChildren(ctx, dir, "", device, nil, walk)
	var nested staleNestedLocation
	if errors.As(err, &nested) {
		return string(nested), nil
	}
	return "", err
}

func staleDiscoveryError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", failed("stale_discovery_failed", "pemindaian kandidat tidak selesai"), err)
}

func (s *Service) ArchiveStale(ctx context.Context, confirmed bool, onProgress func(Progress)) (StaleBatch, error) {
	return s.archiveStale(ctx, confirmed, time.Now(), onProgress, s.Archive)
}

func (s *Service) archiveStale(ctx context.Context, confirmed bool, now time.Time, onProgress func(Progress), archive func(context.Context, PlanResult, ArchiveOptions) (ArchiveResult, error)) (StaleBatch, error) {
	batch := StaleBatch{Scan: StaleScan{AgeDays: staleAgeDays, Items: []StaleCandidate{}}, Items: []StaleArchiveItem{}}
	if !confirmed {
		return batch, failed("confirmation_required", "archive-stale memerlukan --yes; tinjau dengan scan")
	}
	if s.Config.Remote == "" {
		return batch, failed("config", "remote belum dikonfigurasi")
	}
	scan, targets, err := s.scanStale(ctx, now, fsops.MountsUnder)
	batch.Scan = scan
	if err != nil {
		return batch, err
	}
	cutoff := staleCutoff(now)
	var anyFailed bool
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return batch, err
		}
		result, err := archive(ctx, target.plan, ArchiveOptions{Confirmed: true, OnProgress: onProgress, recheckStale: target.recheck(cutoff)})
		item := StaleArchiveItem{SourceRel: target.plan.SourceRel, State: "archived", Archive: &result}
		if err != nil {
			anyFailed = true
			item.State, item.ErrorCode, item.Detail = "failed", ErrorCode(err), err.Error()
			if result.ArchiveStatus != "ready" && item.ErrorCode == staleChangedCode {
				item.State = "skipped_changed"
			}
		}
		batch.Items = append(batch.Items, item)
		if ctx.Err() != nil {
			return batch, ctx.Err()
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, exec.ErrNotFound) {
			return batch, err
		}
		if result.SourceStatus == "partial" || result.SourceStatus == "quarantined" {
			break
		}
	}
	if anyFailed {
		return batch, failed("stale_archive_failed", "satu atau lebih kandidat tidak selesai diarsipkan dan dihapus")
	}
	return batch, nil
}

func (target staleTarget) recheck(cutoff time.Time) func(context.Context, string) error {
	return func(ctx context.Context, path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		changed := func() error {
			return failed(staleChangedCode, "kandidat berubah sejak pemindaian; sumber tidak dihapus")
		}
		dir, err := fsops.OpenDir(path)
		if err != nil {
			return changed()
		}
		defer dir.Close()
		if err := matchDirectoryIdentityAt(int(dir.Fd()), ".", target.plan.device, target.plan.inode); err != nil {
			return changed()
		}
		if marker, err := staleGitMarker(dir, target.plan.device); err != nil || marker != unix.S_IFDIR {
			return changed()
		}
		state, status, err := snapshot.CheckStaleGit(ctx, path, cutoff)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, exec.ErrNotFound) {
			return err
		}
		if err != nil || status != "candidate" || state.Head != target.git.Head {
			return changed()
		}
		nested, err := staleNested(ctx, dir, target.plan.device)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || nested != "" || matchPublicDirectory(path, dir) != nil {
			return changed()
		}
		return nil
	}
}
