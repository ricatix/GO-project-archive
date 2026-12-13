package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
	"project-archive/internal/snapshot"
)

const quarantinePrefix = ".project-archive-quarantine-"
const quarantineSourceName = "source"

type removalJournal struct {
	ID         string `json:"id"`
	Source     string `json:"source"`
	Quarantine string `json:"quarantine"`
	Device     uint64 `json:"device"`
	Inode      uint64 `json:"inode"`
	State      string `json:"state"`
}

func (j removalJournal) filename() string { return quarantinePrefix + j.ID + ".json" }

func (j removalJournal) save(work *os.File, initial bool) error {
	fd := int(work.Fd())
	tmp := j.filename() + "." + randomID() + ".tmp"
	tmpFD, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(fd, tmp, 0)
	f := os.NewFile(uintptr(tmpFD), tmp)
	err = json.NewEncoder(f).Encode(j)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if initial {
		err = fsops.RenameExclusive(fd, tmp, fd, j.filename())
	} else {
		err = unix.Renameat(fd, tmp, fd, j.filename())
	}
	if err != nil {
		return err
	}
	return work.Sync()
}

func pendingRecovery(workdir string) error {
	work, err := fsops.OpenDir(workdir)
	if err != nil {
		return err
	}
	defer work.Close()
	names, err := work.Readdirnames(-1)
	if err != nil {
		return err
	}
	slices.Sort(names)
	var pending []error
	for _, name := range names {
		id, ok := strings.CutPrefix(name, quarantinePrefix)
		if !ok {
			continue
		}
		id, ok = strings.CutSuffix(id, ".json")
		if !ok || !validID(id) {
			continue
		}
		var j removalJournal
		f, err := openRunFile(work, name)
		if err == nil {
			d := json.NewDecoder(io.LimitReader(f, 1<<20))
			err = d.Decode(&j)
			if err == nil && d.Decode(new(json.RawMessage)) != io.EOF {
				err = errors.New("journal memiliki data tambahan")
			}
			f.Close()
		}
		journalPath := filepath.Join(workdir, name)
		if err != nil || j.ID != id || !filepath.IsAbs(j.Source) || filepath.Clean(j.Source) != j.Source ||
			j.Quarantine != filepath.Join(filepath.Dir(j.Source), quarantinePrefix+id, quarantineSourceName) ||
			!validRemovalState(j.State) {
			pending = append(pending, fmt.Errorf("journal pemulihan arsip %s tidak dapat divalidasi: %q", id, journalPath))
			continue
		}
		pending = append(pending, fmt.Errorf("arsip %s memiliki journal pemulihan (%s): sumber %q, karantina %q, journal %q; periksa sebelum melanjutkan mutasi", id, j.State, j.Source, j.Quarantine, journalPath))
	}
	if len(pending) > 0 {
		return failed("recovery_pending", errors.Join(pending...).Error())
	}
	return nil
}

func validRemovalState(state string) bool {
	switch state {
	case "prepared", "quarantined", "deleting", "deleted":
		return true
	default:
		return false
	}
}

type quarantineChecks struct {
	scan   func(context.Context, string, *os.File, string, []string, bool) (*snapshot.Tree, error)
	guard  func(context.Context, string, *snapshot.Tree) error
	unlink func(context.Context, *os.File, string, *snapshot.Tree) error
}

func (s *Service) removeSource(ctx context.Context, p PlanResult, tree *snapshot.Tree, r ArchiveResult, o ArchiveOptions) (ArchiveResult, error) {
	scan := func(ctx context.Context, abs string, parent *os.File, name string, rules []string, full bool) (*snapshot.Tree, error) {
		if abs != p.Source {
			return snapshot.ScanMoved(ctx, abs, parent, name, p.Source, rules, s.Config.AlwaysKeep)
		}
		return snapshot.ScanAtWithPolicy(ctx, abs, parent, name, rules, s.Config.AlwaysKeep, full)
	}
	return s.quarantineSource(ctx, p, tree, r, o, quarantineChecks{scan: scan, guard: guardRemoval, unlink: unlinkTree})
}

func (s *Service) quarantineSource(ctx context.Context, p PlanResult, baseline *snapshot.Tree, r ArchiveResult, o ArchiveOptions, checks quarantineChecks) (ArchiveResult, error) {
	if o.KeepSource {
		return r, nil
	}
	if !o.Confirmed || r.ArchiveStatus != "ready" || !validID(r.ID) || r.Source != p.Source || r.Remote != p.Remote {
		return r, failed("source_removal_not_authorized", "penghapusan memerlukan konfirmasi dan arsip terverifikasi untuk sumber serta tujuan yang ditinjau")
	}
	kept := func(err error) (ArchiveResult, error) {
		return r, fmt.Errorf("%w: %w", failed("source_kept", "arsip terverifikasi, sumber tidak dihapus"), err)
	}
	if err := ctx.Err(); err != nil {
		return kept(err)
	}
	if baseline == nil || baseline.Dev != p.device || baseline.Ino != p.inode || baseline.FullDigest == "" {
		return kept(snapshot.ErrSourceChanged)
	}
	if len(baseline.DeleteBlockers) > 0 {
		return kept(errors.New(baseline.DeleteBlockers[0]))
	}
	if o.OnProgress != nil {
		o.OnProgress(Progress{Stage: "delete_source"})
	}
	parentPath, sourceName := filepath.Dir(p.Source), filepath.Base(p.Source)
	parent, err := fsops.OpenDir(parentPath)
	if err != nil {
		return kept(err)
	}
	defer parent.Close()
	parentFD := int(parent.Fd())
	source, err := fsops.OpenDirAt(parentFD, sourceName)
	if err != nil {
		return kept(err)
	}
	defer source.Close()
	if err := matchDirectoryIdentityAt(int(source.Fd()), ".", baseline.Dev, baseline.Ino); err != nil {
		return kept(err)
	}
	before, err := checks.scan(ctx, p.Source, parent, sourceName, s.Config.Exclusions, true)
	if err == nil {
		err = sameRemovalTree(baseline, before)
	}
	if err == nil {
		err = checks.guard(ctx, p.Source, before)
	}
	if err != nil {
		return kept(err)
	}

	work, err := openWorkDir(s.Config.WorkDir)
	if err != nil {
		return kept(err)
	}
	defer work.Close()
	qname := quarantinePrefix + r.ID
	j := removalJournal{
		ID: r.ID, Source: p.Source, Quarantine: filepath.Join(parentPath, qname, quarantineSourceName),
		Device: baseline.Dev, Inode: baseline.Ino, State: "prepared",
	}
	if err := j.save(work, true); err != nil {
		return kept(fmt.Errorf("menyimpan journal karantina: %w", err))
	}
	clearJournal := func() error {
		if err := unix.Unlinkat(int(work.Fd()), j.filename(), 0); err != nil {
			return err
		}
		return work.Sync()
	}
	if err := unix.Mkdirat(parentFD, qname, 0o700); err != nil {
		return kept(errors.Join(err, clearJournal()))
	}
	clean := func(q *os.File) error {
		if err := matchDirectoryAt(parentFD, qname, q); err != nil {
			return err
		}
		if err := unix.Unlinkat(parentFD, qname, unix.AT_REMOVEDIR); err != nil {
			return err
		}
		if err := parent.Sync(); err != nil {
			return err
		}
		return clearJournal()
	}
	q, err := fsops.OpenDirAt(parentFD, qname)
	if err != nil {
		return kept(err)
	}
	defer q.Close()
	qFD := int(q.Fd())
	var qstat unix.Stat_t
	if err := unix.Fstat(qFD, &qstat); err != nil {
		return kept(err)
	}
	if err := checkWorkDir(&qstat); err != nil {
		return kept(errors.Join(err, clean(q)))
	}
	if err := parent.Sync(); err != nil {
		return kept(errors.Join(err, clean(q)))
	}
	if o.recheckStale != nil {
		if err := recheckStaleRemoval(ctx, p.Source, source, o.recheckStale); err != nil {
			return kept(errors.Join(err, clean(q)))
		}
	}
	if err := matchDirectoryAt(parentFD, sourceName, source); err != nil {
		return kept(errors.Join(err, clean(q)))
	}
	public, err := fsops.OpenDir(parentPath)
	if err == nil {
		err = matchDirectoryAt(int(public.Fd()), qname, q)
		public.Close()
	}
	if err != nil {
		return kept(errors.Join(err, clean(q)))
	}
	if err := ctx.Err(); err != nil {
		return kept(errors.Join(err, clean(q)))
	}
	if err := fsops.RenameExclusive(parentFD, sourceName, qFD, quarantineSourceName); err != nil {
		return kept(errors.Join(err, clean(q)))
	}
	r.SourceStatus, r.QuarantinePath = "quarantined", j.Quarantine
	rollback := func(cause error) (ArchiveResult, error) {
		err := matchDirectoryAt(qFD, quarantineSourceName, source)
		if err == nil {
			err = matchPublicDirectory(parentPath, parent)
		}
		if err == nil {
			err = fsops.RenameExclusive(qFD, quarantineSourceName, parentFD, sourceName)
		}
		if err != nil {
			return r, quarantineFailure(r, "karantina tidak dapat dipulihkan", errors.Join(cause, err))
		}
		r.SourceStatus, r.QuarantinePath = "kept", ""
		if err := errors.Join(q.Sync(), parent.Sync()); err != nil {
			return kept(errors.Join(cause, err))
		}
		return kept(errors.Join(cause, clean(q)))
	}
	if err := matchDirectoryAt(qFD, quarantineSourceName, source); err != nil {
		return rollback(err)
	}
	if err := errors.Join(parent.Sync(), q.Sync()); err != nil {
		return rollback(err)
	}
	j.State = "quarantined"
	if err := j.save(work, false); err != nil {
		return rollback(err)
	}
	if err := checks.guard(ctx, j.Quarantine, before); err != nil {
		return rollback(err)
	}
	final, err := checks.scan(ctx, j.Quarantine, q, quarantineSourceName, s.Config.Exclusions, true)
	if err == nil {
		err = sameRemovalTree(before, final)
	}
	if err != nil {
		return rollback(err)
	}
	if o.recheckStale != nil {
		if err := recheckStaleRemoval(ctx, j.Quarantine, source, o.recheckStale); err != nil {
			return rollback(err)
		}
	}

	j.State = "deleting"
	if err := j.save(work, false); err != nil {
		return rollback(err)
	}
	if err := unix.Fstat(qFD, &qstat); err != nil {
		return rollback(err)
	}
	if err := checkWorkDir(&qstat); err != nil {
		return rollback(err)
	}
	if err := matchPublicDirectory(filepath.Dir(j.Quarantine), q); err != nil {
		return rollback(err)
	}
	if err := ctx.Err(); err != nil {
		return rollback(err)
	}
	if err := checks.unlink(ctx, q, quarantineSourceName, final); err != nil {
		if !removalStarted(err) {
			return rollback(err)
		}
		r.SourceStatus = "partial"
		return r, quarantineFailure(r, "penghapusan sumber tidak tuntas", err)
	}
	r.SourceStatus = "deleted"
	if err := q.Sync(); err != nil {
		return r, quarantineFailure(r, "penghapusan selesai tetapi tidak dapat disinkronkan", err)
	}
	j.State = "deleted"
	if err := j.save(work, false); err != nil {
		return r, quarantineFailure(r, "penghapusan selesai tetapi journal tidak dapat diperbarui", err)
	}
	if err := clean(q); err != nil {
		return r, quarantineFailure(r, "penghapusan selesai tetapi pembersihan karantina gagal", err)
	}
	r.QuarantinePath = ""
	return r, nil
}

func recheckStaleRemoval(ctx context.Context, path string, source *os.File, recheck func(context.Context, string) error) error {
	if err := matchPublicDirectory(path, source); err != nil {
		return err
	}
	if err := recheck(ctx, path); err != nil {
		return err
	}
	return matchPublicDirectory(path, source)
}

func sameRemovalTree(before, after *snapshot.Tree) error {
	if len(after.DeleteBlockers) > 0 {
		return errors.New(after.DeleteBlockers[0])
	}
	if before.Dev != after.Dev || before.Ino != after.Ino || before.FullDigest != after.FullDigest ||
		before.PackDigest != after.PackDigest || !slices.EqualFunc(before.Entries, after.Entries, func(a, b snapshot.Entry) bool {
		return a.Path == b.Path && a.Dev == b.Dev && a.Ino == b.Ino && a.Kind == b.Kind && a.Included == b.Included
	}) {
		return snapshot.ErrSourceChanged
	}
	return nil
}

func matchDirectoryIdentityAt(parent int, name string, dev, ino uint64) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || uint64(st.Dev) != dev || st.Ino != ino {
		return snapshot.ErrSourceChanged
	}
	return nil
}

func matchDirectoryAt(parent int, name string, dir *os.File) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		return err
	}
	return matchDirectoryIdentityAt(parent, name, uint64(st.Dev), st.Ino)
}

func matchPublicDirectory(path string, expected *os.File) error {
	public, err := fsops.OpenDir(path)
	if err != nil {
		return err
	}
	defer public.Close()
	return matchDirectoryAt(int(public.Fd()), ".", expected)
}

func quarantineFailure(r ArchiveResult, message string, cause error) error {
	return fmt.Errorf("%w: %w", failed("source_"+r.SourceStatus, fmt.Sprintf("%s: arsip %s, karantina %q", message, r.ID, r.QuarantinePath)), cause)
}
