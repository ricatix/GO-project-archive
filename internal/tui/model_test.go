package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"project-archive/internal/archive"
)

const fixtureID = "1234567890abcdef1234567890abcdef"

// Unused operations intentionally panic through the nil embedded interface.
type keyboardService struct {
	archive.Operations
	archiveOpts archive.ArchiveOptions
	restoredTo  string
	importRoot  string
	importID    string
	deletes     int
	listErr     error
	listEmpty   bool
	planBlocked bool
}

func (*keyboardService) Projects(context.Context, string) ([]archive.Project, error) {
	return []archive.Project{{Name: "demo", Path: "/projects/demo"}, {Name: "other", Path: "/projects/other"}}, nil
}

func (s *keyboardService) Plan(_ context.Context, path string) (archive.PlanResult, error) {
	if s.planBlocked {
		return archive.PlanResult{Source: path, Blockers: []string{"metadata Git berada di luar proyek"}}, nil
	}
	n := int64(2 << 20)
	return archive.PlanResult{Source: path, Remote: "poc:archive", SourceBytes: &n, EstimatedFreeBytes: &n, EstimatedPackBytes: &n, Exclusions: []string{"node_modules/"}, Excluded: []string{"node_modules/temp"}}, nil
}

func (s *keyboardService) Archive(_ context.Context, _ archive.PlanResult, opts archive.ArchiveOptions) (archive.ArchiveResult, error) {
	s.archiveOpts = opts
	for i := range 1000 {
		opts.OnProgress(archive.Progress{Stage: "upload", DoneBytes: int64(i)})
	}
	return archive.ArchiveResult{ID: fixtureID, ArchiveStatus: "ready", SourceStatus: "kept"}, nil
}

func archiveFixture() archive.ArchiveInfo {
	return archive.ArchiveInfo{Manifest: archive.Manifest{ID: fixtureID, Name: "demo", SourceRel: "demo", ArchivedAt: "2026-01-02T12:00:00Z", SizeBytes: 2000}, Ready: true}
}

func (s *keyboardService) List(context.Context) (archive.Catalog, error) {
	if s.listErr != nil {
		return archive.Catalog{}, s.listErr
	}
	if s.listEmpty {
		return archive.Catalog{}, nil
	}
	return archive.Catalog{Archives: []archive.ArchiveInfo{archiveFixture()}}, nil
}

func (*keyboardService) Inspect(context.Context, string) (archive.ArchiveInfo, error) {
	return archiveFixture(), nil
}

func (s *keyboardService) Restore(_ context.Context, id, to string, _ func(archive.Progress)) (archive.RestoreResult, error) {
	s.restoredTo = to
	return archive.RestoreResult{ID: id, Destination: to}, nil
}

func (s *keyboardService) Delete(_ context.Context, id string, confirmed bool) (archive.DeleteResult, error) {
	if !confirmed {
		panic("delete tanpa konfirmasi")
	}
	s.deletes++
	return archive.DeleteResult{ID: id, Stage: "deleted"}, nil
}

func (s *keyboardService) ImportLegacy(_ context.Context, root, id string) (archive.ImportResult, error) {
	s.importRoot, s.importID = root, id
	return archive.ImportResult{Items: []archive.ImportItem{{LegacyID: id, ID: fixtureID, Status: "imported"}}}, nil
}

func TestKeyboardFlow(t *testing.T) {
	svc := &keyboardService{}
	m := newModel(t.Context(), svc, archive.Config{ProjectsRoot: "/projects", Remote: "poc:archive"})
	h := harness{t, m}
	h.step(tea.WindowSizeMsg{Width: 80, Height: 24})
	h.exec(m.Init())
	h.want("Ukuran sumber: 2.00 MiB")
	h.runes("/")
	h.runes("DEMO")
	h.key(tea.KeyEnter)
	h.want("demo")
	h.key(tea.KeyEnter)
	h.want("Simpan sumber", "node_modules/temp", "/projects/demo", "poc:archive")
	h.key(tea.KeyDown)
	h.key(tea.KeyEnter)
	h.want("Arsipkan & hapus folder lokal")
	h.key(tea.KeyEnter) // Enter bukan jawaban ya.
	h.want("Konfirmasi dibatalkan")
	h.key(tea.KeyEnter)
	h.key(tea.KeyEnter)
	h.want("Arsip: siap (ready)", "Sumber: disimpan (kept)", fixtureID)
	if !svc.archiveOpts.KeepSource || svc.archiveOpts.Confirmed {
		t.Fatalf("pilihan default bukan simpan sumber: %+v", svc.archiveOpts)
	}

	h.key(tea.KeyTab)
	h.want("2026-01-02", "1.95 KiB", fixtureID)
	h.runes("/")
	h.runes(fixtureID)
	h.key(tea.KeyEnter)
	h.key(tea.KeyEnter)
	h.want("/projects/demo", "Salinan di remote tidak dihapus")
	h.step(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/tmp/a\n/tmp/b"), Paste: true})
	h.key(tea.KeyEnter)
	h.want("Input ditolak", "Tinjau pemulihan")
	if svc.restoredTo != "" {
		t.Fatal("paste invalid memicu restore")
	}
	h.runes("/tmp/restored")
	h.key(tea.KeyEnter)
	h.want("Dipulihkan ke: /tmp/restored")
	if svc.restoredTo != "/tmp/restored" {
		t.Fatal("restore tidak memakai lokasi yang diketik")
	}
	h.key(tea.KeyEsc)
	h.runes("d")
	h.want("Hapus arsip", "demo", fixtureID, "poc:archive")
	h.key(tea.KeyEsc)
	h.want("Konfirmasi dibatalkan")
	if svc.deletes != 0 {
		t.Fatal("menutup konfirmasi memicu delete")
	}
	h.runes("d")
	h.step(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y"), Paste: true})
	if svc.deletes != 0 {
		t.Fatal("paste memicu delete")
	}
	h.runes("d")
	h.runes("y")
	if svc.deletes != 1 {
		t.Fatal("y tidak memicu delete")
	}
	h.key(tea.KeyEsc)

	h.runes("i")
	h.want("/Volumes/EXTERNAL/Project-Archive", "Sumber lama tidak akan dihapus", "semua item")
	h.key(tea.KeyCtrlU)
	h.runes("/tmp/legacy")
	h.key(tea.KeyTab)
	h.runes("pilot-01")
	h.key(tea.KeyEnter)
	h.want("pilot-01", "Sumber lama tidak akan dihapus")
	h.runes("y")
	h.want("pilot-01", "diimpor", fixtureID)
	if svc.importRoot != "/tmp/legacy" || svc.importID != "pilot-01" {
		t.Fatalf("impor bukan pilot terpilih: %q %q", svc.importRoot, svc.importID)
	}
	h.key(tea.KeyEsc)
	svc.listErr = &archive.Failure{Code: "remote_unavailable", Message: "remote memuat \x1b[31m\n界\u202E"}
	h.runes("r")
	h.want("Remote tidak dapat diakses", `\x1b`, `\n`, `\u202e`)
	if strings.Contains(m.View(), "Belum ada arsip") {
		t.Fatal("remote gagal ditampilkan sebagai katalog kosong")
	}
}

func TestProjectReviewScrollKeepsDefaultAction(t *testing.T) {
	m := newModel(t.Context(), &keyboardService{}, archive.Config{})
	m.plan = archive.PlanResult{
		Source: "/projects/demo", Remote: "poc:archive", PolicyVersion: 1,
		UserExclusions: []string{"scratch"}, AlwaysKeep: []string{"apps/api/__pycache__/patch"},
		Findings: []archive.Finding{
			{Subproject: "apps/api", Ecosystem: "Python", Path: "apps/api/__pycache__", RuleID: "python.pycache", Evidence: "modul.py", Reason: "cache kompilasi", Decision: "partial", ExcludedBytes: 2048, ProtectedEntries: 1},
			{Subproject: "apps/web", Ecosystem: "Node", Path: "apps/web/node_modules", RuleID: "node.modules", Evidence: "package.json\x1b]52;c;payload\a", Reason: "override\naktif\u202e", Decision: "keep", ProtectedEntries: 1},
		},
	}
	m.open(projectReview)
	h := harness{t, m}
	h.want("Simpan sumber", "Kebijakan otomatis (v1)", "apps/api", "2.00 KiB", "Pengecualian literal pengguna", "Override: selalu simpan", "PgUp/PgDn")
	h.key(tea.KeyPgDown)
	h.want("Rincian per subproyek", "Dikecualikan sebagian", "2.00 KiB tidak masuk arsip", "1 entri dilindungi", "Dipertahankan", `\x1b`, `\n`, `\u202e`)
	h.step(tea.WindowSizeMsg{Width: 40, Height: 10})
	for range 10 {
		h.key(tea.KeyPgDown)
	}
	h.want(`\u202e`)
	for _, line := range strings.Split(m.View(), "\n") {
		if ansi.StringWidth(line) > 40 {
			t.Fatalf("rincian tidak dibungkus setelah resize: %q", line)
		}
	}
	for range 10 {
		h.key(tea.KeyPgUp)
	}
	h.step(tea.WindowSizeMsg{Width: 80, Height: 24})
	h.want("> Simpan sumber")
	h.key(tea.KeyEnter)
	if opts := m.svc.(*keyboardService).archiveOpts; !opts.KeepSource || opts.Confirmed {
		t.Fatalf("menggulir rincian mengubah aksi default: %+v", opts)
	}
}

func TestBrowseDistinguishesEmptyConfigAndBlocked(t *testing.T) {
	svc := &keyboardService{listEmpty: true, planBlocked: true}
	m := newModel(t.Context(), svc, archive.Config{})
	h := harness{t, m}
	h.exec(m.Init())
	h.want("Terblokir: metadata Git", "Ukuran sumber: belum diketahui")
	h.key(tea.KeyEnter)
	h.want("Pengarsipan terblokir", "metadata Git berada di luar proyek")
	h.key(tea.KeyEnter)
	if svc.archiveOpts.OnProgress != nil {
		t.Fatal("review terblokir memulai arsip")
	}
	h.key(tea.KeyEsc)
	h.key(tea.KeyTab)
	h.want("Konfigurasi belum lengkap")
	m.cfg.Remote = "poc:archive"
	h.runes("r")
	h.want("Remote terhubung", "Belum ada arsip siap dipulihkan")
}

type slowPlanService struct {
	*keyboardService
	started    chan string
	canceled   chan struct{}
	allowFirst chan struct{}
}

func (s *slowPlanService) Plan(ctx context.Context, path string) (archive.PlanResult, error) {
	s.started <- path
	if path == "/projects/demo" {
		<-ctx.Done()
		close(s.canceled)
		<-s.allowFirst
		return archive.PlanResult{Blockers: []string{"hasil kedaluwarsa"}}, ctx.Err()
	}
	return s.keyboardService.Plan(ctx, path)
}

type folderService struct {
	*keyboardService
	list func(context.Context, string) ([]archive.Project, error)
}

func (s folderService) Projects(ctx context.Context, path string) ([]archive.Project, error) {
	return s.list(ctx, path)
}

func TestBrowseProjectSubfolders(t *testing.T) {
	folders := map[string][]string{"/projects": {"first", "group"}, "/projects/group": {"alpha", "empty", "unreadable"}, "/projects/group/alpha": {"deep"}, "/projects/group/empty": {}}
	svc := folderService{&keyboardService{}, func(_ context.Context, path string) ([]archive.Project, error) {
		names, ok := folders[path]
		if !ok {
			return nil, errors.New("akses ditolak")
		}
		var projects []archive.Project
		for _, n := range names {
			projects = append(projects, archive.Project{Name: n, Path: path + "/" + n})
		}
		return projects, nil
	}}
	m := newModel(t.Context(), svc, archive.Config{ProjectsRoot: "/projects", Remote: "fixture:archive"})
	h := harness{t, m}
	h.exec(m.Init())
	h.key(tea.KeyDown)
	h.key(tea.KeyRight)
	h.want("Folder: group", "> alpha")
	h.runes("/")
	h.runes("alp")
	h.key(tea.KeyLeft)
	h.key(tea.KeyRight)
	h.want("Folder: group", "Cari proyek:")
	h.key(tea.KeyEnter)
	h.key(tea.KeyTab)
	h.key(tea.KeyRight)
	h.key(tea.KeyLeft)
	h.want("[Arsip]")
	h.key(tea.KeyTab)
	h.runes("r")
	h.want("Filter: alp", "> alpha")
	h.key(tea.KeyRight)
	h.want("Folder: group/alpha", "> deep")
	h.key(tea.KeyEnter)
	h.want("Sumber: /projects/group/alpha/deep", "> Simpan sumber")
	h.key(tea.KeyEsc)
	h.want("Folder: group/alpha")
	h.key(tea.KeyLeft)
	h.want("> alpha")
	h.key(tea.KeyDown)
	h.key(tea.KeyRight)
	h.want("Folder: group/empty", "Tidak ada subfolder di sini.")
	h.key(tea.KeyLeft)
	h.want("> empty")
	h.key(tea.KeyDown)
	h.key(tea.KeyRight)
	h.want("Folder: group/unreadable", "akses ditolak")
	h.key(tea.KeyEnter)
	folders["/projects/group/unreadable"] = []string{"recovered"}
	h.runes("r")
	h.want("> recovered")
	h.key(tea.KeyLeft)
	h.want("> unreadable")
	h.key(tea.KeyLeft)
	h.want("> group")
	h.key(tea.KeyLeft)
	h.want("Folder: (akar proyek)", "> group")
	h.step(tea.WindowSizeMsg{Width: 40, Height: 5})
	h.want("Folder: (akar proyek)", "> group", "→ buka")
	lines := strings.Split(m.View(), "\n")
	if len(lines) > 5 {
		t.Fatal(lines)
	}
	for _, l := range lines {
		if ansi.StringWidth(l) > 40 {
			t.Fatal(l)
		}
	}
}

func TestStaleFolderListingAfterUp(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	svc := folderService{&keyboardService{}, func(ctx context.Context, dir string) ([]archive.Project, error) {
		if dir == "/projects" {
			return []archive.Project{{Name: "group", Path: "/projects/group"}}, nil
		}
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return []archive.Project{{Name: "stale", Path: dir + "/stale"}}, nil
	}}
	m := newModel(t.Context(), svc, archive.Config{ProjectsRoot: "/projects"})
	h := harness{t, m}
	h.exec(m.Init())
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRight})
	if cmd == nil {
		t.Fatal("child lookup missing")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("child not loaded")
	}
	h.key(tea.KeyLeft)
	h.key(tea.KeyEnter)
	h.want("Folder: (akar proyek)", "Memuat proyek")
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("child not canceled")
	}
	release <- struct{}{}
	select {
	case msg := <-done:
		h.step(msg)
	case <-time.After(time.Second):
		t.Fatal("child lookup did not finish")
	}
	h.want("> group")
	if strings.Contains(m.View(), "> stale") {
		t.Fatal("stale listing")
	}
}
func TestSlowLookupCoalescesSelection(t *testing.T) {
	svc := &slowPlanService{&keyboardService{}, make(chan string, 2), make(chan struct{}), make(chan struct{})}
	defer close(svc.allowFirst)
	m := newModel(t.Context(), svc, archive.Config{})
	h := harness{t, m}
	_, first := m.Update(m.Init()())
	done := make(chan tea.Msg, 1)
	go func() { done <- first() }()
	select {
	case path := <-svc.started:
		if path != "/projects/demo" {
			t.Fatal(path)
		}
	case <-time.After(time.Second):
		t.Fatal("lookup awal tidak mulai")
	}
	for _, key := range []tea.KeyType{tea.KeyDown, tea.KeyUp, tea.KeyDown, tea.KeyEnter} {
		if _, cmd := m.Update(tea.KeyMsg{Type: key}); cmd != nil {
			t.Fatal("lookup baru atau aksi dijalankan sebelum lookup lama selesai")
		}
	}
	h.want("Memeriksa proyek terpilih")
	select {
	case <-svc.canceled:
	case <-time.After(time.Second):
		t.Fatal("lookup lama tidak dibatalkan")
	}
	svc.allowFirst <- struct{}{}
	select {
	case msg := <-done:
		h.step(msg)
	case <-time.After(time.Second):
		t.Fatal("lookup lama tidak berhenti")
	}
	if path := <-svc.started; path != "/projects/other" {
		t.Fatal(path)
	}
	h.key(tea.KeyEnter)
	h.want("/projects/other", "Simpan sumber")
	if strings.Contains(m.View(), "hasil kedaluwarsa") {
		t.Fatal("hasil lookup lama menimpa pilihan aktif")
	}
}

func TestCancelPreservesFinalStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := newModel(ctx, &keyboardService{}, archive.Config{})
	h := harness{t, m}
	started := make(chan struct{})
	batch := m.startOperation("Arsipkan", func(ctx context.Context, progress func(archive.Progress)) (any, error) {
		progress(archive.Progress{Stage: "verify"})
		close(started)
		<-ctx.Done()
		return archive.ArchiveResult{ID: fixtureID, ArchiveStatus: "ready", SourceStatus: "quarantined", QuarantinePath: "/tmp/quarantine/source"}, ctx.Err()
	})().(tea.BatchMsg)
	done := make(chan tea.Msg, 1)
	go func() { done <- batch[0]() }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("operasi tidak mulai")
	}
	m.Update(batch[1]())
	h.want("Memverifikasi")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd != nil {
		t.Fatal("Ctrl+C keluar sebelum menerima hasil operasi")
	}
	h.want("Menunggu operasi berhenti")
	select {
	case msg := <-done:
		_, cmd = m.Update(msg)
	case <-time.After(time.Second):
		t.Fatal("operasi tidak menerima pembatalan")
	}
	if cmd == nil || !errors.Is(m.quitErr, context.Canceled) {
		t.Fatal("Ctrl+C tidak keluar setelah hasil akhir")
	}
	h.want("Arsip: siap (ready)", "dikarantina", "/tmp/quarantine/source")
}

type harness struct {
	t *testing.T
	m *model
}

func (h harness) exec(cmd tea.Cmd) {
	h.t.Helper()
	if cmd == nil {
		return
	}
	if msg := cmd(); msg != nil {
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, item := range batch {
				h.exec(item)
			}
		} else {
			h.step(msg)
		}
	}
}

func (h harness) step(msg tea.Msg) {
	h.t.Helper()
	_, cmd := h.m.Update(msg)
	h.exec(cmd)
}

func (h harness) key(k tea.KeyType) { h.step(tea.KeyMsg{Type: k}) }
func (h harness) runes(s string)    { h.step(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}) }

func (h harness) want(parts ...string) {
	h.t.Helper()
	view := h.m.View()
	lines := strings.Split(view, "\n")
	if len(lines) > 24 || strings.ContainsAny(view, "\x1b\r\u202E") {
		h.t.Fatalf("tampilan tidak aman: %q", view)
	}
	for _, line := range lines {
		if ansi.StringWidth(line) > 80 {
			h.t.Fatalf("baris terlalu lebar: %q", line)
		}
	}
	for _, part := range parts {
		if !strings.Contains(view, part) {
			h.t.Fatalf("%q tidak terlihat:\n%s", part, view)
		}
	}
}
