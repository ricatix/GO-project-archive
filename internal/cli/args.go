package cli

import (
	"fmt"
	"strings"
)

const usage = `Penggunaan: project-archive [--config <path>] [--json] <perintah>

  plan <path>                            Tinjau sumber, tujuan, dan pengecualian.
  scan [--json]                          Tinjau repo Git untuk arsip batch tanpa mengubah sumber.
  archive-stale --yes [--json]            Pindai ulang, arsipkan kandidat, lalu hapus sumber jika aman.
  archive <path> [--yes | --keep-source]  Arsipkan proyek, lalu hapus sumber kecuali diminta menyimpannya.
  archive <path> --resume <id> --keep-source
                                         Lanjutkan unggahan tanpa menghapus sumber.
  list                                   Tampilkan arsip yang siap dipulihkan.
  restore <id> [--to <path>]              Pulihkan tanpa menimpa tujuan atau menghapus arsip.
  delete <id> [--yes]                     Hapus arsip dari remote.
  import-legacy <archive-root> [--id <legacy-id>]
                                         Impor arsip Bash tanpa menghapus data lama.
  help                                   Tampilkan panduan ini.

Tanpa perintah, antarmuka terminal dibuka jika stdin dan stdout adalah TTY.
Penghapusan dengan --json atau tanpa TTY memerlukan --yes.
archive-stale selalu memerlukan --yes, termasuk di terminal interaktif.
Gunakan -- sebelum operand yang diawali tanda minus.
`

type arguments struct {
	command, operand, config, to, resume, legacyID string
	json, yes, keep                                bool
}

func parse(args []string) (arguments, error) {
	var a arguments
	var first error
	reject := func(format string, values ...any) {
		if first == nil {
			first = fmt.Errorf(format, values...)
		}
	}
	seen := make(map[string]bool)
	var operands int
	literal := false
	for i := 0; i < len(args); i++ {
		token := args[i]
		if !literal && token == "--" {
			literal = true
			continue
		}
		if literal || !strings.HasPrefix(token, "-") || token == "-" {
			if a.command == "" {
				a.command = token
				if token == "" {
					reject("perintah tidak boleh kosong")
				}
			} else {
				if operands == 0 {
					a.operand = token
				}
				operands++
			}
			continue
		}
		flag, value, inline := strings.Cut(token, "=")
		if flag == "-h" {
			flag = "--help"
		}
		if seen[flag] {
			reject("flag %q diberikan lebih dari sekali", flag)
		}
		seen[flag] = true
		var destination *string
		switch flag {
		case "--config":
			destination = &a.config
		case "--to":
			destination = &a.to
		case "--resume":
			destination = &a.resume
		case "--id":
			destination = &a.legacyID
		case "--json", "--yes", "--keep-source", "--help":
			if inline {
				reject("flag %q tidak menerima nilai", flag)
				continue
			}
			switch flag {
			case "--json":
				a.json = true
			case "--yes":
				a.yes = true
			case "--keep-source":
				a.keep = true
			}
			continue
		default:
			reject("flag tidak dikenal: %q", flag)
			continue
		}
		if !inline && i+1 < len(args) && (args[i+1] == "-" || !strings.HasPrefix(args[i+1], "-")) {
			i++
			value = args[i]
		}
		if value == "" {
			reject("flag %q memerlukan nilai", flag)
		}
		*destination = value
	}

	var want int
	switch a.command {
	case "", "help", "list", "scan", "archive-stale":
	case "plan", "archive", "restore", "delete", "import-legacy":
		want = 1
	default:
		reject("perintah tidak dikenal: %q", a.command)
	}
	if seen["--help"] {
		if a.command == "help" {
			reject("gunakan help atau --help, bukan keduanya")
		}
		if operands != 0 {
			reject("--help tidak menerima operand")
		}
		a.command, want = "help", 0
	}
	if operands != want || (want != 0 && a.operand == "") {
		reject("perintah %q memerlukan %d operand", a.command, want)
	}
	for _, rule := range []struct{ flag, command string }{
		{"--keep-source", "archive"}, {"--resume", "archive"}, {"--to", "restore"}, {"--id", "import-legacy"},
	} {
		if seen[rule.flag] && a.command != rule.command {
			reject("flag %s hanya berlaku untuk %s", rule.flag, rule.command)
		}
	}
	if a.yes && a.command != "archive" && a.command != "delete" && a.command != "archive-stale" {
		reject("flag --yes hanya berlaku untuk archive, delete, dan archive-stale")
	}
	if a.yes && a.keep {
		reject("flag --yes dan --keep-source tidak dapat digunakan bersamaan")
	}
	if seen["--resume"] && !a.keep {
		reject("flag --resume memerlukan --keep-source")
	}
	return a, first
}
