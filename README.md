# project-archive

Arsipkan proyek ke satu remote rclone, lalu pulihkan dari mesin lain tanpa katalog lokal. Mulai dengan `--keep-source`: tanpa flag itu, `archive` meminta izin untuk menghapus folder lokal setelah arsip terverifikasi.

## Pasang dan atur tujuan

Pasang [rclone](https://rclone.org/install/) ≥1.70 secara terpisah. Git diperlukan untuk proyek Git; penghapusan sumber juga membutuhkan `lsof`.

Untuk memasang dari [GitHub Releases](https://github.com/ricatix/GO-project-archive/releases), unduh `SHA256SUMS` dan keempat binary dari rilis yang sama ke satu direktori. Jalankan `shasum -a 256 -c SHA256SUMS` di direktori itu. Pasang hanya binary yang sesuai dengan OS (`darwin` untuk macOS, `linux` untuk Linux) dan arsitektur (`arm64` atau `amd64`).

Untuk memasang hasil build lokal, jalankan `sh scripts/build-release.sh` dengan Go ≥1.25. Hasilnya ada di `dist/`. Jika `project-archive` yang sudah terpasang adalah skrip Bash lama, salin skrip ke direktori privat di luar `PATH`, pertahankan mode executable-nya, dan cek salinan sebelum mengganti skrip. Salinan itu dapat dipasang kembali jika perlu rollback. Contoh pemasangan hasil build lokal di macOS ARM64:

```sh
mkdir -p "$HOME/.local/bin"
install -m 0755 dist/project-archive-darwin-arm64 "$HOME/.local/bin/project-archive"
```

Siapkan remote privat melalui `rclone config`, di luar aplikasi:

- [Google Drive](https://rclone.org/drive/): buat remote `drive` bertipe `drive`. Untuk namespace baru gunakan OAuth client pribadi dan scope `drive.file` jika cukup; scope ini tidak otomatis membuka semua file lama. Selesaikan login rclone dengan akun tujuan. Contoh tujuan: `drive:Project-Archive`.
- [Amazon S3](https://rclone.org/s3/): buat remote `s3` bertipe `s3`, pilih AWS, region dan kredensial dari environment atau role rclone. Sediakan bucket privat yang sudah ada. Contoh tujuan: `s3:bucket-pribadi/project-archive`. Gunakan prefix khusus dan uji restore pada akun sendiri sebelum menyimpan salinan tunggal.

Cek nama remote dengan `rclone listremotes`. Simpan JSON berikut di `~/.config/project-archive/config.json` (atau `$XDG_CONFIG_HOME/project-archive/config.json`), atau berikan `--config <file>`. Jangan tulis token atau key di file ini.

```json
{
  "projects_root": "~/Project",
  "remote": "drive:Project-Archive",
  "work_dir": "~/.cache/project-archive",
  "exclusions": []
}
```

Gunakan `work_dir` privat di luar proyek dan arsip lama. Satu penulis per namespace remote: lock workspace lokal tidak mengoordinasikan beberapa mesin. Pastikan kapasitas lokal cukup untuk payload sementara, dan untuk hasil ekstraksi saat restore.

## Siklus pertama tanpa penghapusan

```sh
project-archive plan ~/Project/contoh
project-archive archive ~/Project/contoh --keep-source
project-archive list
project-archive restore <id> --to ~/contoh-pulih
```

Ganti `<id>` dengan ID keluaran `archive` atau `list`. Parent tujuan harus sudah ada. Folder tujuan sendiri **tidak boleh ada**, termasuk symlink. Tanpa `--to`, restore memakai lokasi relatif asal di bawah `projects_root`. Restore mengecek ukuran dan SHA-256 sebelum mengekstrak ke staging, tidak menimpa folder dan tidak menghapus remote.

`plan` tidak menulis apa pun. Pada monorepo, satu pratinjau dapat menampilkan keputusan berbeda untuk setiap subproyek. Lihat `plan <path> --json` untuk data terstruktur atau buka tinjauan proyek di TUI (`PgDn` / `PgUp` untuk rincian). Angka per temuan adalah byte yang tidak masuk snapshot **sebelum kompresi**, bukan besarnya upload atau ruang disk yang pasti bebas. Melewati direktori tidak menghapusnya dari sumber.

Pemindai mengenali artefak Node/Next, Python, Rust/Cargo, Gradle, Maven, .NET, Dart/Flutter, dan PHP/Composer dari penanda lokal. Contoh: virtual environment berisi `pyvenv.cfg` berbeda dari file `.env`; `vendor/` milik Go berbeda dari instalasi Composer. Nama `dist/`, `target/`, `build/`, atau `vendor/` saja bukan izin untuk membuang isinya. File tracked, `.git`, file konfigurasi `.env` dan `.env.local`, serta manifest dan lockfile proyek tidak dibuang oleh deteksi otomatis. Manifest dan lockfile paket di dalam `node_modules/` dilewati, kecuali dilacak Git atau dipilih lewat `always_keep`. `.gitignore` tidak dipakai sebagai daftar pengecualian. Scanner tidak mengunduh dependensi atau memeriksa apakah registry masih menyediakan versi yang dipakai.

Tambahkan `"always_keep": ["api/vendor/acme/paket-privat/"]` di config untuk mempertahankan patch manual atau dependensi yang tidak bisa diunduh kembali. Isinya path literal relatif ke akar proyek yang diarsipkan, bukan glob. `always_keep` mengalahkan **deteksi otomatis**; `exclusions` yang kamu tulis sendiri tetap berlaku, kecuali pada file tracked atau metadata Git. Jika keputusan berubah sejak tinjauan, jalankan `plan` kembali. Restore selalu menggunakan payload yang sudah tersimpan, bukan aturan deteksi terbaru.

Saat mengarsipkan, symlink absolut yang menunjuk langsung ke file atau folder di dalam snapshot disimpan sebagai symlink relatif. Link di folder sumber tidak diubah. Jika link dilacak Git, working tree hasil restore dapat menampilkan perubahan link; indeks dan riwayat Git tetap disimpan. Link absolut ke luar proyek, ke target yang tidak ikut arsip, atau yang melewati symlink lain tetap diblokir.

Linked worktree atau metadata Git eksternal tidak didukung. Snapshot menyimpan mode rwx yang didukung, bukan ownership, ACL atau xattr; metadata yang tidak bisa dipertahankan dapat memblokir penghapusan.

Tanpa argumen, terminal interaktif membuka TUI. Di tab Proyek, `→` membuka folder terpilih, `←` naik ke induknya, dan `/` mencari di folder saat ini. `Enter` meninjau folder terpilih tanpa langsung mengarsipkan. `Esc` kembali dari tinjauan dan `Tab` berpindah antara Proyek dan Arsip. Pilihan awal tinjauan adalah **Simpan sumber**. Untuk skrip gunakan `--json` (ukuran dalam byte); hasil dan error tersedia di stdout, bukan dari scraping tampilan terminal.

## Pemindaian dan pengarsipan batch manual

```sh
project-archive scan
project-archive archive-stale --yes
```

`scan [--json]` meninjau repo di bawah `projects_root` tanpa mengubah proyek atau mengakses remote rclone. Kandidat harus punya Git remote, working tree bersih (termasuk tidak ada file untracked yang tidak diabaikan Git), dan commit HEAD yang **lebih lama dari 90 hari**. Umur dihitung dari waktu commit HEAD, bukan waktu terakhir folder dibuka atau diedit.

`archive-stale --yes [--json]` memindai ulang, lalu mencoba mengarsipkan kandidat satu per satu. Jalankan perintah ini secara manual setelah meninjau hasil `scan`. `--yes` selalu wajib, termasuk di TTY. Pemeriksaan keselamatan yang sama dengan `archive <path>` tetap berlaku: arsip harus terverifikasi dan sumber diperiksa ulang sebelum boleh dihapus. Jika ada item yang gagal atau dilewati karena berubah, perintah keluar dengan status 1; lihat status masing-masing item untuk membedakan arsip siap dari sumber yang benar-benar dihapus. Kriteria pemilihan batch tidak berlaku untuk `archive <path>`.

## Integritas, retry dan pemulihan

Satu ID memiliki `snapshot.tar.zst` dan `manifest.json`. Setelah upload, aplikasi **membaca kembali seluruh payload** untuk mencocokkan SHA-256 sebelum memublikasikan dan membaca kembali manifest. Perhitungkan waktu, bandwidth dan biaya download backend. Payload tanpa manifest tidak dianggap arsip siap. Bila upload atau verifikasi gagal, pertahankan sumber. Ikuti `retry_path` dan perintah retry pada hasil, misalnya `project-archive archive ~/Project/contoh --resume <id> --keep-source`. Jangan menghapus folder run selama masih membutuhkan retry. Setelah tidak diperlukan, bersihkan hanya folder run privat yang ditunjuk, bukan workspace atau folder karantina secara keseluruhan.

Untuk membebaskan ruang, tutup editor, terminal yang berada di proyek dan watcher dahulu. `archive <path>` membutuhkan konfirmasi; tanpa TTY harus menggunakan `--yes`. Konfirmasi tidak melewati pemeriksaan keselamatan. Setelah publikasi, aplikasi membandingkan sumber, memeriksa pemakaiannya, lalu memindahkannya ke karantina sebelum pemeriksaan terakhir. Ini bukan perlindungan terhadap penulis lain yang sengaja berpacu; jangan gunakan pada filesystem aktif atau dikelola bersama.

| Status sumber | Tindakan |
|---|---|
| `kept` | Sumber tetap di tempat. Jika penghapusan ditolak, baca alasannya; jangan paksa. |
| `quarantined` | Jangan hapus karantina. Periksa path yang dilaporkan dan occupant baru di lokasi asal. Pulihkan ke lokasi kosong. |
| `partial` | Sebagian isi mungkin sudah terhapus. Restore dari ID terverifikasi ke folder terpisah; jangan gabungkan atau menimpa secara otomatis. |
| `deleted` | Gunakan `list` dan `restore` untuk memulihkan. |

Jurnal sisa crash memblokir mutasi baru. Catat ID serta path jurnal dan karantina, periksa integritas hasil restore, selamatkan perubahan lokal yang tersisa, baru selesaikan recovery manual. `archive_status=unconfirmed` berarti publikasi manifest belum dapat dipastikan, bukan izin menghapus sumber.

`delete <id>` adalah tindakan tersendiri pada **remote**. Tinjau nama, ID dan tujuan sebelum menyetujui. Jika hanya sebagian objek terhapus, ulangi untuk ID yang sama setelah memeriksa status; jangan purge folder remote. Setelah sumber dihapus, remote mungkin satu-satunya salinan. Atur versioning/retensi backend dan simpan backup independen bila perlu. SHA-256 mendeteksi kerusakan, bukan enkripsi atau bukti keaslian manifest terhadap penulis remote. Riwayat Git, hook, konfigurasi dan file lokal dapat memuat rahasia. Batasi akses dan gunakan [rclone crypt](https://rclone.org/crypt/) sebagai named remote bila membutuhkan enkripsi sisi klien; simpan konfigurasi pemulihannya di tempat aman.

## Migrasi arsip Bash

Gunakan `project-archive import-legacy <archive-root> --id <legacy-id>` untuk pilot satu item. `archive-root` memuat `items/` dan `manifests/`. Importer hanya membaca sumber itu; ia tidak menjalankan `restore` Bash atau mengembalikan proyek ke `~/Project`. Jalankan `list`, restore ID baru ke lokasi terpisah, dan cocokkan file, izin dan data Git. Ulangi impor untuk memastikan `already_imported`. Hanya setelah pilot diterima, jalankan tanpa `--id` untuk seluruh koleksi. Tidak ada penghapusan otomatis arsip lama.

Lisensi: [MIT](LICENSE).
