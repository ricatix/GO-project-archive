package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"project-archive/internal/archive"
	"project-archive/internal/snapshot"
)

func TestStaleCLI(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projects, work := filepath.Join(root, "projects"), filepath.Join(root, "work")
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{projects, bin} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, text string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	missing := func(path string) {
		t.Helper()
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%q seharusnya tidak ada: %v", path, err)
		}
	}
	config := func(name, remote string) string {
		t.Helper()
		data, err := json.Marshal(map[string]string{"projects_root": projects, "work_dir": work, "remote": remote})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, name)
		write(path, string(data), 0600)
		return path
	}
	remoteRoot := filepath.Join(root, "remote")
	cfg := config("config.json", "fixture:remote")
	t.Chdir(root)
	noRemote := config("without-remote.json", "")
	run := func(t *testing.T, interactive bool, want int, args ...string) (string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		if got := Run(t.Context(), args, strings.NewReader("yes\n"), &out, &stderr, interactive); got != want {
			t.Fatalf("%q: exit = %d, ingin %d\nstdout: %s\nstderr: %s", args, got, want, &out, &stderr)
		}
		return out.String(), stderr.String()
	}
	decode := func(t *testing.T, out, stderr, wantCode string, result any) {
		t.Helper()
		var env struct {
			OK     *bool           `json:"ok"`
			Result json.RawMessage `json:"result"`
			Error  *commandError   `json:"error"`
		}
		d := json.NewDecoder(strings.NewReader(out))
		if err := d.Decode(&env); err != nil {
			t.Fatalf("envelope %q: %v", out, err)
		}
		if stderr != "" || d.Decode(new(any)) != io.EOF || env.OK == nil || *env.OK != (wantCode == "") || len(env.Result) == 0 ||
			(wantCode == "" && env.Error != nil) || (wantCode != "" && (env.Error == nil || env.Error.Code != wantCode || env.Error.Message == "")) {
			t.Fatalf("envelope tidak sesuai (%q): %s / %q", wantCode, out, stderr)
		}
		if result != nil {
			if err := json.Unmarshal(env.Result, result); err != nil {
				t.Fatalf("result %s: %v", env.Result, err)
			}
		}
	}

	t.Run("flag dan konfirmasi", func(t *testing.T) {
		out, stderr := run(t, false, 0, "help")
		if !strings.Contains(out, "archive-stale --yes") || stderr != "" {
			t.Fatalf("kontrak help: %q / %q", out, stderr)
		}
		for _, args := range [][]string{
			{"archive", "--yes"}, {"archive-stale", "--yes", "operand"}, {"scan", "operand"},
			{"archive-stale", "--yes", "--keep-source"}, {"archive-stale", "--yes", "--resume=archive-id"},
			{"archive-stale", "--yes", "--to=path"}, {"archive-stale", "--yes", "--id=legacy-id"},
			{"scan", "--yes"},
		} {
			out, stderr := run(t, false, 2, append(args, "--config", cfg, "--json")...)
			decode(t, out, stderr, "usage", nil)
		}
		out, stderr = run(t, true, 2, "--config", noRemote, "archive-stale")
		if out != "" || !strings.Contains(stderr, "--yes") || strings.Contains(stderr, "Ketik") {
			t.Fatalf("TTY tidak boleh menampilkan prompt batch: %q / %q", out, stderr)
		}
		out, stderr = run(t, false, 2, "archive-stale", "--config", cfg, "--json")
		decode(t, out, stderr, "confirmation_required", nil)
		out, stderr = run(t, false, 2, "archive-stale", "--yes", "--config", noRemote, "--json")
		decode(t, out, stderr, "config", nil)
		missing(work)
		missing(remoteRoot)
	})

	rclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(root, "rclone.conf")
	write(conf, "[fixture]\ntype = local\n", 0600)
	t.Setenv("RCLONE_CONFIG", conf)
	t.Setenv("RCLONE_FIXTURE_REAL", rclone)
	t.Setenv("RCLONE_FIXTURE_MODE", "")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), gitPath, append([]string{"-C", dir}, args...)...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	const filename, fileText = "tracked.txt", "isi fixture\n"
	fixture := func(name string, committed time.Time) string {
		t.Helper()
		source := filepath.Join(projects, name)
		if err := os.MkdirAll(source, 0700); err != nil {
			t.Fatal(err)
		}
		git(source, "init", "--quiet", "--template=")
		write(filepath.Join(source, filename), fileText, 0600)
		git(source, "add", "--", filename)
		date := fmt.Sprintf("%d +0000", committed.Unix())
		t.Setenv("GIT_AUTHOR_DATE", date)
		t.Setenv("GIT_COMMITTER_DATE", date)
		git(source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "fixture")
		git(source, "remote", "add", "origin", "https://example.invalid/repo.git")
		return source
	}

	t.Run("tanpa kandidat tidak mengakses remote", func(t *testing.T) {
		marker := filepath.Join(root, "rclone.called")
		t.Setenv("RCLONE_FIXTURE_MARKER", marker)
		write(filepath.Join(bin, "rclone"), "#!/bin/sh\n: > \"$RCLONE_FIXTURE_MARKER\"\nexit 1\n", 0700)
		out, stderr := run(t, false, 0, "archive-stale", "--yes", "--config", cfg, "--json")
		var batch archive.StaleBatch
		decode(t, out, stderr, "", &batch)
		if batch.Scan.AgeDays != 90 || batch.Items == nil || len(batch.Items) != 0 || batch.Scan.Items == nil || len(batch.Scan.Items) != 0 {
			t.Fatalf("batch kosong: %s", out)
		}
		out, stderr = run(t, false, 0, "archive-stale", "--yes", "--config", cfg)
		if stderr != "" || !strings.Contains(out, "Kandidat: 0 dari 0 item") || !strings.Contains(out, "Diarsipkan: 0") {
			t.Fatalf("tampilan batch kosong: %q / %q", out, stderr)
		}
		missing(marker)
		missing(work)
		missing(remoteRoot)
	})

	const oldName, recentName = "python/old", "baru"
	now := time.Now().UTC().Truncate(time.Second)
	oldCommit := now.AddDate(0, 0, -91)
	old := fixture(oldName, oldCommit)
	fixture(recentName, now.AddDate(0, 0, -89))
	const nonGitName = "non-git"
	if err := os.Mkdir(filepath.Join(projects, nonGitName), 0700); err != nil {
		t.Fatal(err)
	}
	t.Run("scan baca saja dan ambang umur HEAD", func(t *testing.T) {
		marker := filepath.Join(root, "scan-rclone.called")
		t.Setenv("RCLONE_FIXTURE_MARKER", marker)
		out, stderr := run(t, false, 0, "scan", "--config", noRemote, "--json")
		var scan archive.StaleScan
		decode(t, out, stderr, "", &scan)
		if scan.AgeDays != 90 || len(scan.Items) != 3 || scan.Items[0].SourceRel != recentName || scan.Items[0].Status != "recent_commit" ||
			scan.Items[1].SourceRel != nonGitName || scan.Items[1].Status != "not_git" {
			t.Fatalf("seleksi scan: %s", out)
		}
		candidate := scan.Items[2]
		if candidate.Source != old || candidate.SourceRel != oldName || candidate.Status != "candidate" || candidate.LastCommitAt == nil || !candidate.LastCommitAt.Equal(oldCommit) {
			t.Fatalf("kandidat scan: %s", out)
		}
		out, stderr = run(t, false, 0, "--config", noRemote, "scan")
		if stderr != "" || !strings.Contains(out, nonGitName+": not_git") || !strings.Contains(out, "90 hari") ||
			!strings.Contains(out, oldName+": candidate") || !strings.Contains(out, recentName+": recent_commit") {
			t.Fatalf("tampilan scan: %q / %q", out, stderr)
		}
		missing(marker)
		missing(work)
		missing(remoteRoot)
	})

	t.Run("scan gagal tidak menampilkan seleksi kosong", func(t *testing.T) {
		rootGit := filepath.Join(projects, ".git")
		if err := os.Mkdir(rootGit, 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(rootGit); err != nil {
				t.Error(err)
			}
		})
		out, stderr := run(t, false, 1, "scan", "--config", noRemote)
		if out != "" || !strings.Contains(stderr, "projects_root") {
			t.Fatalf("kegagalan discovery tampak seperti seleksi sukses: %q / %q", out, stderr)
		}
		out, stderr = run(t, false, 1, "scan", "--config", noRemote, "--json")
		decode(t, out, stderr, "stale_discovery_failed", nil)
		missing(work)
		missing(remoteRoot)
	})

	t.Run("perubahan sebelum packing dilewati tanpa upload", func(t *testing.T) {
		gitWrapper := filepath.Join(bin, "git")
		t.Setenv("STALE_FIXTURE_GIT", gitPath)
		t.Setenv("STALE_FIXTURE_SOURCE", old)
		statusMarker := filepath.Join(root, "seen-status")
		t.Setenv("STALE_FIXTURE_STATUS_MARKER", statusMarker)
		write(gitWrapper, `#!/bin/sh
source= status=
for arg; do
  if [ "$arg" = "$STALE_FIXTURE_SOURCE" ]; then source=yes; fi
  if [ "$arg" = --porcelain=v1 ]; then status=yes; fi
done
if [ "$source$status" = yesyes ]; then
  if [ -f "$STALE_FIXTURE_STATUS_MARKER" ]; then
    printf '%s' 'berubah sejak scan' > "$STALE_FIXTURE_SOURCE/untracked.txt" || exit 1
  else
    : > "$STALE_FIXTURE_STATUS_MARKER" || exit 1
  fi
fi
exec "$STALE_FIXTURE_GIT" "$@"
`, 0700)
		t.Cleanup(func() {
			for _, file := range []string{gitWrapper, filepath.Join(old, "untracked.txt")} {
				if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
					t.Error(err)
				}
			}
		})
		rcloneMarker := filepath.Join(root, "prepack-rclone.called")
		t.Setenv("RCLONE_FIXTURE_MARKER", rcloneMarker)
		out, stderr := run(t, false, 1, "archive-stale", "--yes", "--config", cfg, "--json")
		var batch archive.StaleBatch
		decode(t, out, stderr, "stale_archive_failed", &batch)
		if len(batch.Items) != 1 || batch.Items[0].SourceRel != oldName || batch.Items[0].State != "skipped_changed" || batch.Items[0].ErrorCode != "stale_candidate_changed" {
			t.Fatalf("perubahan kandidat tidak tercermin: %s", out)
		}
		if data, err := os.ReadFile(filepath.Join(old, "untracked.txt")); err != nil || string(data) != "berubah sejak scan" {
			t.Fatalf("perubahan sumber hilang: %q, %v", data, err)
		}
		if err := os.Remove(filepath.Join(old, "untracked.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(statusMarker); err != nil {
			t.Fatal(err)
		}
		out, stderr = run(t, false, 1, "archive-stale", "--yes", "--config", cfg)
		if !strings.Contains(out, oldName+": skipped_changed") || !strings.Contains(out, "stale_candidate_changed") || strings.Contains(stderr, "Mengemas snapshot") {
			t.Fatalf("tampilan kandidat yang dilewati: %q / %q", out, stderr)
		}
		missing(rcloneMarker)
		missing(remoteRoot)
	})

	readbackLog := filepath.Join(root, "payload.readback")
	t.Setenv("STALE_FIXTURE_READBACK", readbackLog)
	write(filepath.Join(bin, "rclone"), `#!/bin/sh
if [ "$1" = cat ]; then
  case "$2" in
    */snapshot.tar.zst)
      if [ "$RCLONE_FIXTURE_MODE" = corrupt ]; then
        printf '%s' 'readback tidak cocok'
        exit 0
      fi
      "$RCLONE_FIXTURE_REAL" "$@" || exit $?
      printf '%s\n' "$2" > "$STALE_FIXTURE_READBACK"
      exit $?
      ;;
    */manifest.json)
      if [ "${RCLONE_FIXTURE_MODE:-}" = mutate ]; then
        "$RCLONE_FIXTURE_REAL" "$@" || exit $?
        printf '%s' 'perubahan saat publish' > "$RCLONE_FIXTURE_SOURCE/untracked.txt"
        exit $?
      fi
      ;;
  esac
fi
exec "$RCLONE_FIXTURE_REAL" "$@"
`, 0700)
	guardLog := filepath.Join(root, "lsof.called")
	t.Setenv("STALE_FIXTURE_LSOF_LOG", guardLog)
	write(filepath.Join(bin, "lsof"), `#!/bin/sh
printf '%s\n' "$6" >> "$STALE_FIXTURE_LSOF_LOG"
[ -s "$STALE_FIXTURE_READBACK" ] || exit 2
exit 1
`, 0700)

	t.Run("verifikasi gagal tanpa penghapusan", func(t *testing.T) {
		t.Setenv("RCLONE_FIXTURE_MODE", "corrupt")
		out, stderr := run(t, false, 1, "archive-stale", "--yes", "--config", cfg)
		for _, text := range []string{oldName + ": failed", "verification_failed", "ID arsip:", "Status sumber: kept", "Direktori untuk melanjutkan:"} {
			if !strings.Contains(out, text) {
				t.Fatalf("%q tidak muncul dalam hasil gagal: %q / %q", text, out, stderr)
			}
		}
		if !strings.Contains(stderr, "Memverifikasi snapshot") || strings.Contains(stderr, "Menghapus sumber lokal") {
			t.Fatalf("tahap verifikasi gagal: %q", stderr)
		}
		if data, err := os.ReadFile(filepath.Join(old, filename)); err != nil || string(data) != fileText {
			t.Fatalf("sumber berubah atau hilang: %q, %v", data, err)
		}
		missing(guardLog)
	})

	t.Run("perubahan saat publish mempertahankan sumber", func(t *testing.T) {
		t.Setenv("RCLONE_FIXTURE_MODE", "mutate")
		t.Setenv("RCLONE_FIXTURE_SOURCE", old)
		out, stderr := run(t, false, 1, "archive-stale", "--yes", "--config", cfg, "--json")
		var batch archive.StaleBatch
		decode(t, out, stderr, "stale_archive_failed", &batch)
		if len(batch.Items) != 1 || batch.Items[0].SourceRel != oldName || batch.Items[0].State != "failed" || batch.Items[0].Archive == nil ||
			batch.Items[0].Archive.ID == "" || batch.Items[0].Archive.ArchiveStatus != "ready" || batch.Items[0].Archive.SourceStatus != "kept" {
			t.Fatalf("batch kehilangan hasil publikasi: %s", out)
		}
		if data, err := os.ReadFile(filepath.Join(old, "untracked.txt")); err != nil || string(data) != "perubahan saat publish" {
			t.Fatalf("perubahan sumber hilang: %q, %v", data, err)
		}
		if err := os.Remove(filepath.Join(old, "untracked.txt")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("arsip terverifikasi dapat dipulihkan", func(t *testing.T) {
		head := git(old, "rev-parse", "HEAD")
		if err := os.Remove(readbackLog); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		tree, err := snapshot.Scan(t.Context(), old, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		wantExit, wantCode, state, sourceStatus := 0, "", "archived", "deleted"
		if os.Getuid() == 0 || os.Geteuid() == 0 || len(tree.DeleteBlockers) != 0 {
			wantExit, wantCode, state, sourceStatus = 1, "stale_archive_failed", "failed", "kept"
		}
		out, stderr := run(t, false, wantExit, "archive-stale", "--yes", "--config", cfg, "--json")
		var batch archive.StaleBatch
		decode(t, out, stderr, wantCode, &batch)
		if len(batch.Items) != 1 || batch.Items[0].SourceRel != oldName || batch.Items[0].State != state || batch.Items[0].Archive == nil {
			t.Fatalf("hasil pengarsipan: %s", out)
		}
		archived := batch.Items[0].Archive
		if archived.ID == "" || archived.ArchiveStatus != "ready" || archived.SourceStatus != sourceStatus {
			t.Fatalf("status arsip: %s", out)
		}
		if readback, err := os.ReadFile(readbackLog); err != nil || string(readback) != "fixture:remote/"+archived.ID+"/snapshot.tar.zst\n" {
			t.Fatalf("payload arsip tidak dibaca balik: %q, %v", readback, err)
		}
		if wantExit == 0 {
			missing(old)
			guards, err := os.ReadFile(guardLog)
			if err != nil || !strings.Contains(string(guards), old+"\n") || !strings.Contains(string(guards), ".project-archive-quarantine-") {
				t.Fatalf("guard sumber atau karantina tidak terlihat: %q, %v", guards, err)
			}
		} else {
			if data, err := os.ReadFile(filepath.Join(old, filename)); err != nil || string(data) != fileText {
				t.Fatalf("guard tidak mempertahankan sumber: %q, %v", data, err)
			}
			t.Logf("penghapusan native diblokir; restore diuji dari arsip terverifikasi: %s", batch.Items[0].Detail)
		}
		dest := filepath.Join(root, "pulih")
		out, stderr = run(t, false, 0, "restore", archived.ID, "--to", dest, "--config", cfg, "--json")
		decode(t, out, stderr, "", nil)
		if data, err := os.ReadFile(filepath.Join(dest, filename)); err != nil || string(data) != fileText {
			t.Fatalf("konten restore: %q, %v", data, err)
		}
		if got := git(dest, "rev-parse", "HEAD"); got != head {
			t.Fatalf("HEAD restore = %q, ingin %q", got, head)
		}
	})
}
