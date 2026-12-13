package tui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"project-archive/internal/archive"
)

func (m *model) View() string {
	if m.height == 1 {
		return ansi.Truncate("Project Archive · Perbesar terminal", m.width, "…")
	}
	head := "Project Archive  /  [Proyek]  Arsip"
	if m.archives {
		head = "Project Archive  /  Proyek  [Arsip]"
	}
	var body []string
	var help string
	if m.page == browse {
		body, help = m.browseView(m.height - 2)
	} else {
		details := m.page != restoreReview && m.page != importReview && m.operation == nil
		if !details {
			body, help = m.pageView()
		} else {
			m.prepareDetails()
			body = detailWindow(m.details, m.height-2, m.scroll)
			help = m.detailsHelp
		}
	}
	lines := make([]string, 0, min(m.height, len(body)+2))
	lines = append(lines, head)
	lines = append(lines, body[:min(len(body), m.height-2)]...)
	lines = append(lines, help)
	for i, line := range lines {
		lines[i] = ansi.Truncate(safeText(line), m.width, "…")
	}
	return strings.Join(lines, "\n")
}

func (m *model) pageView() ([]string, string) {
	switch m.page {
	case projectReview, sourceConfirmation:
		return m.projectView()
	case restoreReview:
		return m.restoreView()
	case deleteReview:
		return m.deleteView()
	case importReview, importConfirmation:
		return m.importView()
	case activity:
		return m.activityView()
	case warnings:
		return append([]string{"Peringatan katalog"}, m.catalog.Warnings...), "Esc kembali"
	default:
		return nil, ""
	}
}

func (m *model) browseView(budget int) ([]string, string) {
	body := []string{}
	if !m.archives {
		rel, err := filepath.Rel(m.cfg.ProjectsRoot, m.projectDir)
		switch {
		case err != nil:
			rel = m.projectDir
		case rel == ".":
			rel = "(akar proyek)"
		}
		body = append(body, "Folder: "+filepath.ToSlash(rel))
	}
	if m.notice != "" {
		body = append(body, m.notice)
	}
	noun, help := "proyek", "→ buka · ← naik · Enter tinjau · ↑/↓ pilih · / cari · Tab arsip · r ulang · q keluar"
	if m.width < ansi.StringWidth(help) {
		help = "→ buka · ← naik · Enter tinjau · / cari · Tab · r · q"
	}
	if m.archives {
		noun, help = "arsip", "Enter pulihkan · d hapus · i impor · / cari · Tab proyek · r ulang · q keluar"
	}
	if m.filtering {
		body = append(body, "Cari "+noun+": "+m.filterField().display(m.width-12))
		help = "Enter terapkan · Esc batal · Ctrl+U kosongkan"
		if m.filterField().invalid {
			body = append(body, "Input ditolak: ketik satu baris tanpa karakter kontrol.")
		}
	} else if q := m.filterField().value; q != "" {
		body = append(body, "Filter: "+q)
	}
	switch {
	case m.archives && m.cfg.Remote == "":
		return append(body, "Konfigurasi belum lengkap: isi field remote."), help
	case m.wantedLookup != nil && m.wantedLookup.kind != planLookup:
		return append(body, "Memuat "+noun+"…"), help
	case m.listErr != nil:
		label := "Daftar proyek tidak dapat dibaca"
		if m.archives {
			label = "Remote tidak dapat diakses"
		}
		return append(body, label+": "+m.listErr.Error()), help
	}
	if m.archives {
		body = append(body, "Remote terhubung: "+m.cfg.Remote)
		if n := len(m.catalog.Warnings); n > 0 {
			body = append(body, fmt.Sprintf("Peringatan katalog: %d · w lihat rincian", n))
		}
		if len(m.catalog.Archives) == 0 {
			return append(body, "Belum ada arsip siap dipulihkan."), help
		}
		if len(m.archiveRows) == 0 {
			return append(body, "Tidak ada arsip yang cocok."), help
		}
		return m.archiveList(body, budget), help
	}
	if len(m.projects) == 0 {
		return append(body, "Tidak ada subfolder di sini."), help
	}
	if len(m.projectRows) == 0 {
		return append(body, "Tidak ada proyek yang cocok."), help
	}
	switch remaining := budget - len(body); {
	case remaining <= 0:
		return body, help
	case remaining == 1:
		return append(body, selection(true)+m.projects[m.projectRows[m.index]].Name), help
	}
	var preview []string
	switch {
	case m.wantedLookup != nil:
		preview = append(preview, "Memeriksa proyek terpilih…")
	case m.planErr != nil:
		preview = append(preview, "Proyek tidak dapat diperiksa: "+m.planErr.Error())
	default:
		preview = append(preview, planSizes(m.plan)...)
		if len(m.plan.Blockers) != 0 {
			preview = append(preview, "Terblokir: "+m.plan.Blockers[0])
		}
	}
	body = append(body, fmt.Sprintf("%d/%d proyek", m.index+1, len(m.projectRows)))
	space := budget - len(body)
	if space >= len(preview)+2 {
		space -= len(preview) + 1
	} else {
		preview = nil
	}
	rows := min(len(m.projectRows), space)
	start := listStart(m.index, rows, len(m.projectRows))
	for i := start; i < start+rows; i++ {
		body = append(body, selection(i == m.index)+m.projects[m.projectRows[i]].Name)
	}
	if len(preview) > 0 {
		body = append(append(body, ""), preview...)
	}
	return body, help
}

func (m *model) archiveList(body []string, budget int) []string {
	body = append(body, fmt.Sprintf("%d/%d arsip · ↑/↓ pilih", m.index+1, len(m.archiveRows)))
	rows := min(len(m.archiveRows), max((budget-len(body))/2, 1))
	start := listStart(m.index, rows, len(m.archiveRows))
	for i := start; i < start+rows; i++ {
		a := m.catalog.Archives[m.archiveRows[i]]
		date, _, _ := strings.Cut(a.ArchivedAt, "T")
		body = append(body, selection(i == m.index)+date+"  "+size(a.SizeBytes)+"  "+a.Name)
		body = append(body, "  ID: "+a.ID)
	}
	return body
}

func listStart(index, rows, length int) int { return min(max(0, index-rows/2), length-rows) }

func selection(active bool) string {
	if active {
		return "> "
	}
	return "  "
}

func (m *model) projectView() ([]string, string) {
	p := m.plan
	remote := p.Remote
	if remote == "" {
		remote = "belum dikonfigurasi"
	}
	rows := []string{"Tinjau proyek", "Sumber: " + p.Source, "Tujuan: " + remote}
	rows = append(rows, planSizes(p)...)
	var help string
	switch {
	case m.page == sourceConfirmation:
		rows[0] = "Konfirmasi: Arsipkan & hapus folder lokal"
		rows = append(rows, "Tutup editor dan watcher. Jangan ubah sumber selama operasi.", "Data yang dikecualikan tidak dapat dipulihkan dari arsip ini.")
		help = "PgUp/PgDn rincian · y arsipkan & hapus · Esc batal"
	case len(p.Blockers) > 0:
		rows = appendSection(rows, "Pengarsipan terblokir:", p.Blockers, "")
		help = "PgUp/PgDn rincian · Esc kembali"
	default:
		rows = append(rows, selection(!m.deleteSource)+"Simpan sumber", selection(m.deleteSource)+"Arsipkan & hapus folder lokal")
		help = "PgUp/PgDn rincian · ↑/↓ atau Tab pilih aksi · Enter lanjut · Esc kembali"
		if m.width < 69 {
			help = "PgUp/PgDn · Tab aksi · Enter · Esc"
		}
	}
	if p.SourceBytes != nil && p.EstimatedPackBytes != nil {
		rows = append(rows, "Total tidak masuk arsip (logis sebelum kompresi): "+size(*p.SourceBytes-*p.EstimatedPackBytes))
	}
	rows = append(rows, fmt.Sprintf("Kebijakan otomatis (v%d): byte logis sebelum kompresi", p.PolicyVersion))
	for start := 0; start < len(p.Findings); {
		project := p.Findings[start].Subproject
		end, excluded, partial, kept, n := start, 0, 0, 0, int64(0)
		for end < len(p.Findings) && p.Findings[end].Subproject == project {
			f := p.Findings[end]
			n += f.ExcludedBytes
			switch f.Decision {
			case "exclude":
				excluded++
			case "partial":
				partial++
			case "keep":
				kept++
			}
			end++
		}
		rows = append(rows, fmt.Sprintf("  %s: %d dikecualikan, %d sebagian, %d disimpan · %s tidak masuk", project, excluded, partial, kept, size(n)))
		start = end
	}
	if len(p.Findings) == 0 {
		msg := "  Tidak ada temuan otomatis."
		if p.SourceBytes == nil {
			msg = "  Temuan belum diketahui."
		}
		rows = append(rows, msg)
	}
	rows = appendSection(rows, "Pengecualian literal pengguna:", p.UserExclusions, "Tidak ada.")
	rows = appendSection(rows, "Override: selalu simpan", p.AlwaysKeep, "Tidak ada.")
	if len(p.Warnings) > 0 {
		rows = appendSection(rows, "Peringatan:", p.Warnings, "")
	}
	if len(p.Findings) != 0 {
		rows = append(rows, "", "Rincian per subproyek (sebelum kompresi):")
	}
	for i, f := range p.Findings {
		if i == 0 || f.Subproject != p.Findings[i-1].Subproject {
			rows = append(rows, "Subproyek: "+f.Subproject)
		}
		var decision string
		switch f.Decision {
		case "exclude":
			decision = "Dikecualikan"
		case "partial":
			decision = "Dikecualikan sebagian"
		case "keep":
			decision = "Dipertahankan"
		}
		rows = append(rows, "  "+decision+": "+f.Path,
			fmt.Sprintf("    %s tidak masuk arsip; %d entri dilindungi", size(f.ExcludedBytes), f.ProtectedEntries),
			"    Ekosistem: "+f.Ecosystem+" · Aturan: "+f.RuleID)
		rows = appendValue(rows, "    Bukti: ", f.Evidence)
		rows = appendValue(rows, "    Alasan: ", f.Reason)
	}
	empty := "Tidak ada path yang dikecualikan."
	if p.SourceBytes == nil {
		empty = "Belum diketahui."
	}
	rows = appendSection(rows, "Tidak ikut arsip dan tidak kembali saat restore:", p.Excluded, empty)
	return rows, help
}

func (m *model) restoreView() ([]string, string) {
	rows := []string{"Tinjau pemulihan", "Arsip: " + m.info.Name, "ID: " + m.info.ID, "", "Tujuan (kosong = lokasi asal):"}
	destination := m.to.display(m.width - 2)
	if m.to.value == "" {
		destination += " " + filepath.Join(m.cfg.ProjectsRoot, filepath.FromSlash(m.info.SourceRel))
	}
	rows = append(rows, "> "+destination)
	if m.to.invalid {
		rows = append(rows, "Input ditolak: ketik satu baris tanpa karakter kontrol.")
	}
	rows = append(rows, "", "Folder harus belum ada; direktori induknya harus sudah ada.", "Salinan di remote tidak dihapus.")
	return rows, "Enter pulihkan · Esc kembali · Ctrl+U kosongkan"
}

func (m *model) deleteView() ([]string, string) {
	if m.wantedLookup != nil {
		return []string{"Hapus arsip", "Memeriksa arsip di remote…"}, "Esc batal"
	}
	if m.deleteErr != nil {
		return []string{"Arsip tidak dapat diperiksa: " + m.deleteErr.Error()}, "Esc kembali"
	}
	rows := []string{"Konfirmasi: Hapus arsip di remote", "Nama: " + m.info.Name, "ID: " + m.info.ID, "Remote: " + m.cfg.Remote, "", "Remote mungkin menyimpan satu-satunya salinan."}
	if !m.info.Ready {
		rows = append(rows, "Payload hilang atau tidak cocok; manifest masih ada.")
	}
	return rows, "y hapus arsip · Esc batal"
}

func (m *model) importView() ([]string, string) {
	rows := []string{"Tinjau impor arsip lama", "Sumber lama tidak akan dihapus.", "Tujuan: " + m.cfg.Remote, ""}
	if m.page == importConfirmation {
		rows = append(rows, "Folder arsip lama: "+m.legacyRoot.value)
		if m.legacyID.value != "" {
			rows = append(rows, "Hanya item dengan ID: "+m.legacyID.value)
		} else {
			rows = append(rows, "Impor semua item dari folder ini.")
		}
		return rows, "y mulai impor · Esc batal"
	}
	root, id := m.legacyRoot.value, m.legacyID.value
	if m.editLegacyID {
		id = m.legacyID.display(m.width - 2)
	} else {
		root = m.legacyRoot.display(m.width - 2)
	}
	rows = append(rows, "Folder arsip lama:", selection(!m.editLegacyID)+root)
	if m.legacyRoot.invalid {
		rows = append(rows, "Folder ditolak: ketik satu baris tanpa karakter kontrol.")
	}
	rows = append(rows, "ID lama (kosong = semua item):", selection(m.editLegacyID)+id)
	if m.legacyID.invalid {
		rows = append(rows, "ID ditolak: ketik satu baris tanpa karakter kontrol.")
	}
	if m.notice != "" {
		rows = append(rows, m.notice)
	}
	return rows, "Tab ganti field · Enter lanjut · Esc kembali · Ctrl+U kosongkan"
}

func (m *model) activityView() ([]string, string) {
	rows := []string{"Aktivitas  /  " + m.opName}
	if m.operation != nil {
		stage := stageName(m.progress.Stage)
		if m.progress.TotalBytes != nil {
			stage += ": " + size(m.progress.DoneBytes) + " / " + size(*m.progress.TotalBytes)
		} else if m.progress.DoneBytes > 0 {
			stage += ": " + size(m.progress.DoneBytes)
		} else {
			stage += "…"
		}
		rows = append(rows, stage)
		if m.canceling {
			rows = append(rows, "Menunggu operasi berhenti…")
		}
		return rows, "Esc batalkan · Ctrl+C batalkan dan keluar setelah hasil"
	}
	help := "Esc kembali · Tab ganti daftar · r muat ulang · q keluar"
	switch {
	case errors.Is(m.opErr, context.Canceled):
		rows = append(rows, "Operasi dibatalkan.")
	case m.opErr != nil:
		rows = append(rows, "Operasi tidak selesai.")
	default:
		rows = append(rows, "Operasi selesai.")
	}
	switch r := m.result.(type) {
	case archive.ArchiveResult:
		rows = append(rows, "Arsip: "+archiveStatus(r.ArchiveStatus), "Sumber: "+sourceStatus(r.SourceStatus))
		rows = appendValue(rows, "ID: ", r.ID)
		rows = appendValue(rows, "Sumber lokal: ", r.Source)
		rows = appendValue(rows, "Tujuan: ", r.Remote)
		if r.ArchiveBytes != nil {
			rows = append(rows, "Ukuran arsip aktual: "+size(*r.ArchiveBytes))
		}
		rows = appendValue(rows, "Folder karantina: ", r.QuarantinePath)
		rows = appendValue(rows, "Artefak untuk coba lagi: ", r.RetryPath)
		if r.RetryPath != "" && r.ID != "" {
			rows = append(rows, "Coba lagi lewat CLI: archive <sumber> --resume "+r.ID+" --keep-source", "Jika tidak melanjutkan, bersihkan hanya folder percobaan yang ditampilkan.")
		}
	case archive.RestoreResult:
		rows = appendValue(rows, "ID: ", r.ID)
		if m.opErr == nil {
			rows = appendValue(rows, "Dipulihkan ke: ", r.Destination)
		} else {
			rows = appendValue(rows, "Tujuan: ", r.Destination)
		}
	case archive.DeleteResult:
		rows = appendValue(rows, "ID: ", r.ID)
		if m.opErr != nil && r.ID != "" {
			rows = appendValue(rows, "Tahap terakhir: ", r.Stage)
			help = "d tinjau ulang penghapusan · Esc kembali · q keluar"
		}
	case archive.ImportResult:
		rows = append(rows, fmt.Sprintf("%d item dilaporkan", len(r.Items)))
		for _, item := range r.Items {
			rows = append(rows, item.LegacyID+": "+importStatus(item.Status))
			rows = appendValue(rows, "  ID arsip: ", item.ID)
			rows = appendValue(rows, "  Alasan: ", item.Reason)
			if item.RetryPath != "" {
				rows = append(rows, "  Artefak untuk coba lagi: "+item.RetryPath, "  Ulangi impor dengan folder dan ID lama yang sama.")
			}
		}
	}
	if m.opErr != nil && !errors.Is(m.opErr, context.Canceled) {
		rows = appendValue(rows, "Alasan: ", m.opErr.Error())
	}
	return rows, help
}

func stageName(stage string) string {
	switch stage {
	case "packing":
		return "Mengemas snapshot"
	case "upload":
		return "Mengunggah payload"
	case "verify":
		return "Memverifikasi payload"
	case "manifest":
		return "Menerbitkan manifest"
	case "delete_source":
		return "Menghapus sumber lokal"
	case "download":
		return "Mengunduh payload"
	case "extract":
		return "Mengekstrak snapshot"
	default:
		return "Sedang diproses"
	}
}

func archiveStatus(status string) string {
	switch status {
	case "ready":
		return "siap (ready)"
	case "unconfirmed":
		return "belum terkonfirmasi (unconfirmed)"
	case "not_ready":
		return "belum siap (not_ready)"
	default:
		return "status belum tersedia"
	}
}

func sourceStatus(status string) string {
	switch status {
	case "kept":
		return "disimpan (kept)"
	case "quarantined":
		return "dikarantina (quarantined)"
	case "partial":
		return "mungkin tidak utuh (partial); gunakan arsip untuk pemulihan"
	case "deleted":
		return "dihapus (deleted)"
	default:
		return "status belum tersedia"
	}
}

func importStatus(status string) string {
	switch status {
	case "imported":
		return "diimpor"
	case "already_imported":
		return "sudah pernah diimpor"
	case "invalid_legacy":
		return "arsip lama tidak valid"
	case "failed":
		return "gagal diimpor"
	default:
		return status
	}
}

func size(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	units := [...]string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	v, i := float64(n)/1024, 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.2f %s", v, units[i])
}

func optionalSize(n *int64) string {
	if n == nil {
		return "belum diketahui"
	}
	return size(*n)
}

func planSizes(p archive.PlanResult) []string {
	return []string{
		"Ukuran sumber: " + optionalSize(p.SourceBytes),
		"Estimasi data sebelum kompresi: " + optionalSize(p.EstimatedPackBytes),
		"Estimasi ruang bebas jika sumber dihapus: " + optionalSize(p.EstimatedFreeBytes),
	}
}

func appendValue(rows []string, key, value string) []string {
	if value != "" {
		return append(rows, key+value)
	}
	return rows
}

func appendSection(rows []string, title string, lines []string, empty string) []string {
	rows = append(rows, title)
	if len(lines) == 0 {
		return append(rows, "  "+empty)
	}
	for _, line := range lines {
		rows = append(rows, "  "+line)
	}
	return rows
}

func scrollDelta(k tea.KeyMsg) int {
	switch k.Type {
	case tea.KeyUp, tea.KeyPgUp:
		return -1
	case tea.KeyDown, tea.KeyPgDown:
		return 1
	}
	return 0
}

func (m *model) prepareDetails() {
	if m.details == nil || m.detailsWidth != m.width {
		body, help := m.pageView()
		m.details, m.detailsWidth, m.detailsHelp = wrapDetails(body, m.width), m.width, help
	}
}

func (m *model) scrollDetails(k tea.KeyMsg) {
	delta := scrollDelta(k)
	if delta == 0 {
		return
	}
	m.prepareDetails()
	if k.Type == tea.KeyPgDown || k.Type == tea.KeyPgUp {
		delta *= max(1, m.height-4)
	}
	end := max(0, len(m.details)-max(1, m.height-3))
	m.scroll = min(end, max(0, min(m.scroll, end)+delta))
}

func wrapDetails(rows []string, width int) []string {
	wrapped := make([]string, 0, len(rows))
	for _, raw := range rows {
		s := safeText(raw)
		if ansi.StringWidth(s) <= width {
			wrapped = append(wrapped, s)
		} else {
			wrapped = append(wrapped, strings.Split(ansi.Hardwrap(s, width, true), "\n")...)
		}
	}
	return wrapped
}

func detailWindow(rows []string, height, offset int) []string {
	if height <= 0 {
		return nil
	}
	if len(rows) <= height {
		return rows
	}
	bodyRows := max(1, height-1)
	start := min(offset, len(rows)-bodyRows)
	end := start + bodyRows
	visible := rows[start:end:end]
	if height > 1 {
		visible = append(visible, fmt.Sprintf("Rincian %d–%d dari %d · PgUp/PgDn", start+1, end, len(rows)))
	}
	return visible
}
