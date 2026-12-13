package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"project-archive/internal/archive"
)

func terminalText(s string) string {
	var out strings.Builder
	start := 0
	for i, r := range s {
		if !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r) && r != '\u2028' && r != '\u2029' && r != utf8.RuneError {
			continue
		}
		_, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width != 1 {
			continue
		}
		out.WriteString(s[start:i])
		quoted := strconv.QuoteToASCII(s[i : i+width])
		out.WriteString(quoted[1 : len(quoted)-1])
		start = i + width
	}
	if start == 0 {
		return s
	}
	out.WriteString(s[start:])
	return out.String()
}

func byteSize(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10) + " B"
	}
	value := float64(n)
	for _, unit := range [...]string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"} {
		value /= 1024
		if value < 1024 {
			return fmt.Sprintf("%.2f %s", value, unit)
		}
	}
	panic("int64 di luar rentang ukuran IEC")
}

func knownSize(n *int64) string {
	if n == nil {
		return "belum diketahui"
	}
	return byteSize(*n)
}

func printPlan(w io.Writer, p archive.PlanResult) error {
	var err error
	line := func(format string, values ...any) {
		if err == nil {
			_, err = fmt.Fprintf(w, format+"\n", values...)
		}
	}
	remote := p.Remote
	if remote == "" {
		remote = "belum dikonfigurasi"
	}
	line("Sumber: %s", terminalText(p.Source))
	line("Tujuan: %s", terminalText(remote))
	line("Ukuran sumber: %s", knownSize(p.SourceBytes))
	line("Estimasi data sebelum kompresi: %s", knownSize(p.EstimatedPackBytes))
	if p.SourceBytes != nil && p.EstimatedPackBytes != nil {
		line("Total yang tidak masuk arsip (logis sebelum kompresi): %s", byteSize(*p.SourceBytes-*p.EstimatedPackBytes))
	}
	line("Estimasi ruang yang dapat dibebaskan jika sumber dihapus: %s", knownSize(p.EstimatedFreeBytes))
	section := func(title string, paths []string) {
		line("%s:", title)
		if len(paths) == 0 {
			line("  Tidak ada.")
		}
		for _, path := range paths {
			line("  - %s", terminalText(path))
		}
	}
	line("Kebijakan otomatis (v%d): byte logis sebelum kompresi", p.PolicyVersion)
	if len(p.Findings) == 0 {
		if p.SourceBytes == nil {
			line("  Temuan belum diketahui.")
		} else {
			line("  Tidak ada temuan otomatis.")
		}
	}
	for i, f := range p.Findings {
		if i == 0 || f.Subproject != p.Findings[i-1].Subproject {
			line("  Subproyek: %s", terminalText(f.Subproject))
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
		line("    %s: %s", decision, terminalText(f.Path))
		line("      %s tidak masuk arsip; %d entri dilindungi", byteSize(f.ExcludedBytes), f.ProtectedEntries)
		line("      Ekosistem: %s · Aturan: %s", terminalText(f.Ecosystem), terminalText(f.RuleID))
		if f.Evidence != "" {
			line("      Bukti: %s", terminalText(f.Evidence))
		}
		if f.Reason != "" {
			line("      Alasan: %s", terminalText(f.Reason))
		}
	}
	section("Pengecualian literal pengguna", p.UserExclusions)
	section("Override: selalu simpan", p.AlwaysKeep)
	switch {
	case len(p.Excluded) != 0:
		line("Data yang tidak akan kembali saat restore:")
		for _, path := range p.Excluded {
			line("  - %s", terminalText(path))
		}
	case p.SourceBytes != nil:
		line("Data yang dikecualikan: tidak ada.")
	default:
		line("Data yang dikecualikan: belum diketahui.")
	}
	for _, warning := range p.Warnings {
		line("Peringatan: %s", terminalText(warning))
	}
	for _, blocker := range p.Blockers {
		line("Penghalang: %s", terminalText(blocker))
	}
	return err
}

func (c invocation) printResult(value any, ok bool) error {
	var err error
	line := func(format string, values ...any) {
		if err == nil {
			_, err = fmt.Fprintf(c.out, format+"\n", values...)
		}
	}
	warnings := func(items []string) {
		for _, warning := range items {
			fmt.Fprintf(c.errOut, "Peringatan: %s\n", terminalText(warning))
		}
	}
	switch result := value.(type) {
	case string:
		_, err = io.WriteString(c.out, result)
	case archive.PlanResult:
		return printPlan(c.out, result)
	case archiveOutcome:
		printArchiveResult(line, result.ArchiveResult, c.args.keep, result.Retry)
	case archive.StaleScan:
		if ok {
			printStaleScan(line, result)
		}
	case archive.StaleBatch:
		if !ok && len(result.Scan.Items) == 0 {
			break
		}
		printStaleScan(line, result.Scan)
		line("Hasil batch:")
		var archived, changed, failed int
		indent := func(format string, values ...any) { line("  "+format, values...) }
		for _, item := range result.Items {
			switch item.State {
			case "archived":
				archived++
			case "skipped_changed":
				changed++
			case "failed":
				failed++
			}
			line("%s: %s", terminalText(item.SourceRel), terminalText(item.State))
			if item.ErrorCode != "" {
				indent("Kode error: %s", terminalText(item.ErrorCode))
			}
			if item.Detail != "" {
				indent("Alasan: %s", terminalText(item.Detail))
			}
			if a := item.Archive; a != nil {
				retry := ""
				if a.RetryPath != "" && a.ID != "" {
					retry = c.command("archive", []string{"--resume", a.ID, "--keep-source"}, a.Source)
				}
				printArchiveResult(indent, *a, false, retry)
			}
		}
		line("Diarsipkan: %d; dilewati karena berubah: %d; gagal: %d", archived, changed, failed)
	case archive.Catalog:
		if ok {
			if len(result.Archives) == 0 {
				line("Tidak ada arsip yang siap dipulihkan.")
			}
			for _, item := range result.Archives {
				line("%s  %s  %s  %s", terminalText(item.ID), terminalText(item.ArchivedAt), byteSize(item.SizeBytes), terminalText(item.Name))
			}
		}
		warnings(result.Warnings)
	case archive.RestoreResult:
		if ok {
			line("Arsip %s dipulihkan ke %s. Salinan remote tetap ada.", terminalText(result.ID), terminalText(result.Destination))
		} else if result.Destination != "" {
			line("ID arsip: %s", terminalText(result.ID))
			line("Tujuan pemulihan: %s", terminalText(result.Destination))
		}
	case archive.DeleteResult:
		if ok {
			line("Arsip %s (%s) dihapus dari %s.", terminalText(result.Name), terminalText(result.ID), terminalText(result.Remote))
		} else if result.Stage != "review" {
			line("ID arsip: %s", terminalText(result.ID))
			line("Tahap penghapusan: %s", terminalText(result.Stage))
			printRetry(line, c.command("delete", nil, result.ID), "delete <id>")
		}
	case archive.ImportResult:
		if len(result.Items) == 0 && ok {
			line("Tidak ada item arsip lama untuk diimpor.")
		}
		for _, item := range result.Items {
			if item.ID == "" {
				line("%s: %s", terminalText(item.LegacyID), terminalText(item.Status))
			} else {
				line("%s: %s (ID arsip: %s)", terminalText(item.LegacyID), terminalText(item.Status), terminalText(item.ID))
			}
			if item.Reason != "" {
				fmt.Fprintf(c.errOut, "Item %s: %s\n", terminalText(item.LegacyID), terminalText(item.Reason))
			}
			if item.RetryPath != "" {
				line("  Direktori untuk melanjutkan: %s", terminalText(item.RetryPath))
				printRetry(line, c.command("import-legacy", []string{"--id", item.LegacyID}, c.args.operand), "import-legacy <archive-root> --id <legacy-id>")
			}
		}
	}
	return err
}

func printStaleScan(line func(string, ...any), scan archive.StaleScan) {
	line("Seleksi arsip: commit HEAD lebih lama dari %d hari", scan.AgeDays)
	candidates := 0
	for _, item := range scan.Items {
		line("%s: %s", terminalText(item.SourceRel), terminalText(item.Status))
		if item.LastCommitAt != nil {
			line("  Commit HEAD: %s", item.LastCommitAt.UTC().Format(time.RFC3339))
		}
		if item.Detail != "" {
			line("  Alasan: %s", terminalText(item.Detail))
		}
		if item.Status == "candidate" {
			candidates++
		}
	}
	line("Kandidat: %d dari %d item", candidates, len(scan.Items))
}

func printArchiveResult(line func(string, ...any), result archive.ArchiveResult, keep bool, retry string) {
	if result.ID != "" {
		line("ID arsip: %s", terminalText(result.ID))
	}
	line("Status arsip: %s", terminalText(result.ArchiveStatus))
	line("Status sumber: %s", terminalText(result.SourceStatus))
	if result.ArchiveStatus == "ready" && result.SourceStatus == "kept" && !keep {
		line("Arsip terverifikasi, sumber tidak dihapus.")
	}
	if result.ArchiveBytes != nil {
		line("Ukuran aktual arsip: %s", knownSize(result.ArchiveBytes))
	}
	if result.RetryPath != "" {
		line("Direktori untuk melanjutkan: %s", terminalText(result.RetryPath))
		if retry != "" {
			printRetry(line, retry, "archive <path> --resume "+terminalText(result.ID)+" --keep-source")
		}
		line("Untuk membatalkan percobaan ini, bersihkan hanya direktori run di atas.")
	}
	if result.QuarantinePath != "" {
		line("Lokasi karantina: %s", terminalText(result.QuarantinePath))
	}
	if result.SourceStatus == "partial" {
		line("Sumber mungkin tidak utuh. Gunakan ID di atas untuk memulihkannya dari arsip.")
	}
}

func printRetry(line func(string, ...any), command, template string) {
	if terminalText(command) != command {
		line("Ulangi project-archive %s dengan path dan konfigurasi yang sama.", template)
		return
	}
	line("Coba lagi: %s", command)
}

func (c invocation) progress() func(archive.Progress) {
	if c.args.json {
		return nil
	}
	var mu sync.Mutex
	var lastStage string
	var lastMiB int64
	return func(p archive.Progress) {
		mu.Lock()
		defer mu.Unlock()
		miB := p.DoneBytes >> 20
		if lastStage == p.Stage && lastMiB == miB && (p.TotalBytes == nil || p.DoneBytes != *p.TotalBytes) {
			return
		}
		lastStage, lastMiB = p.Stage, miB
		stage := p.Stage
		switch p.Stage {
		case "packing":
			stage = "Mengemas snapshot"
		case "upload":
			stage = "Mengunggah snapshot"
		case "verify":
			stage = "Memverifikasi snapshot"
		case "manifest":
			stage = "Menerbitkan manifest"
		case "delete_source":
			stage = "Menghapus sumber lokal"
		case "download":
			stage = "Mengunduh snapshot"
		case "extract":
			stage = "Mengekstrak snapshot"
		}
		switch {
		case p.TotalBytes != nil:
			fmt.Fprintf(c.errOut, "%s: %s / %s\n", terminalText(stage), byteSize(p.DoneBytes), byteSize(*p.TotalBytes))
		case p.DoneBytes != 0:
			fmt.Fprintf(c.errOut, "%s: %s\n", terminalText(stage), byteSize(p.DoneBytes))
		default:
			fmt.Fprintln(c.errOut, terminalText(stage))
		}
	}
}
