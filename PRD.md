# PRD: project-archive

**Status:** Draf untuk implementasi pertama  
**Platform:** macOS dan Linux  
**Antarmuka:** CLI dan TUI berbasis Bubble Tea, dengan satu core Go

## Masalah dan tujuan

`project-archive` saat ini adalah skrip Bash pribadi yang menyalin seluruh folder proyek ke disk eksternal sebelum menghapus sumbernya. Dependensi unduhan dan cache ikut disalin. Arsip lama berupa direktori, dan operasi restore memindahkannya keluar dari arsip.

Versi baru adalah alat open source untuk membebaskan ruang disk dengan memindahkan proyek yang dipilih ke satu remote rclone. Arsip harus lebih ringkas, tetap bisa ditemukan tanpa katalog lokal, dan bisa dipulihkan tanpa menghapus salinan remote.

### Di luar cakupan rilis pertama

- Web atau desktop GUI, penjadwalan otomatis, dan penghapusan proyek hanya karena usianya.
- Disk eksternal sebagai target arsip baru, replikasi multi-remote, dan sinkronisasi dua arah.
- Pengelolaan login penyedia cloud atau penyimpanan kredensial oleh aplikasi.

Disk eksternal tetap bisa dipakai sebagai sumber impor arsip lama.

## Pengguna dan konfigurasi

Pengguna utama adalah developer yang menumpuk proyek lokal dan ingin memulihkan proyek lengkap ketika perlu melanjutkan pekerjaan. Pengguna dapat mengatur direktori proyek, satu tujuan `remote:path` dari rclone, direktori kerja sementara, dan aturan pengecualian. Aplikasi menggunakan konfigurasi rclone yang sudah ada; dokumentasi rilis harus menjelaskan prasyarat, pemasangan, dan contoh setup S3 serta Google Drive. Build didistribusikan sebagai binary Go per platform dan arsitektur yang didukung; `rclone` dipasang terpisah.

## Pengalaman pengguna

`project-archive` tanpa argumen membuka TUI jika dijalankan di terminal interaktif. CLI menyediakan operasi proyek dan arsip tanpa TUI, serta pemindaian dan pengarsipan batch manual. Tindakan destruktif memerlukan konfirmasi eksplisit. Gunakan `--json` untuk keluaran terstruktur. `plan` dan `scan` tidak mengubah proyek maupun remote.

| Tampilan TUI | Kebutuhan |
|---|---|
| **Projects** | Telusuri subfolder di bawah akar proyek, cari di folder aktif, dan pilih proyek untuk ditinjau. Tampilkan ukuran folder dan estimasi ruang lokal yang bisa dibebaskan. Jelaskan mengapa suatu proyek tidak bisa diproses. |
| **Review** | Tampilkan path sumber, tujuan rclone, aturan pengecualian yang berlaku, data yang tidak akan kembali saat restore, dan pilihan simpan sumber. Aksi destruktif diberi label **Arsipkan & hapus folder lokal**. |
| **Activity** | Pisahkan tahap packing, upload, verifikasi, publikasi manifest, dan penghapusan lokal. Tampilkan progres berbasis byte jika diketahui, tahap berjalan jika tidak, serta hasil dan langkah berikutnya jika gagal. |
| **Archives** | Cari arsip di remote berdasarkan nama atau ID. Tampilkan tanggal, ukuran aktual arsip, dan status akses remote. Pilih lokasi restore dan tinjau sebelum menjalankannya. |

Gunakan unit yang mudah dibaca (`MiB`, `GiB`). Bedakan ukuran sumber, perkiraan ruang yang akan bebas, estimasi data sebelum kompresi, dan ukuran arsip aktual. Keluaran JSON menggunakan byte untuk ukuran dan membedakan estimasi dari pengukuran. Status harus terbaca tanpa mengandalkan warna. Kegagalan mengakses remote tidak boleh tampil sebagai arsip kosong.

| Command | Perilaku |
|---|---|
| `project-archive plan <path>` | Pratinjau proyek, tujuan, pengecualian, estimasi ukuran, dan blocker. |
| `project-archive scan [--json]` | Tinjau repo di bawah `projects_root`. Kandidat punya Git remote, working tree bersih, dan commit HEAD lebih lama dari 90 hari. Tidak memerlukan akses ke remote rclone. |
| `project-archive archive-stale --yes [--json]` | Pindai ulang dan arsipkan kandidat berurutan. `--yes` wajib, termasuk di TTY. Semua pemeriksaan keselamatan `archive <path>` tetap berlaku sebelum penghapusan sumber. |
| `project-archive archive <path> [--yes] [--keep-source]` | Arsipkan proyek. Secara default hapus sumber setelah semua syarat terpenuhi; `--keep-source` hanya membuat arsip. Tanpa TTY, penghapusan memerlukan `--yes`. |
| `project-archive list` | Baca katalog manifest dari remote. |
| `project-archive restore <id> [--to <path>]` | Verifikasi dan pulihkan arsip tanpa menghapus salinan remote atau menimpa tujuan. |
| `project-archive delete <id> [--yes]` | Hapus arsip remote melalui tindakan dan konfirmasi terpisah. |
| `project-archive import-legacy <archive-root>` | Baca arsip Bash lama dan buat arsip baru tanpa mengubah sumber lama. |

## Kontrak arsip dan restore

- **Snapshot proyek:** simpan riwayat Git dan data kerja lokal, termasuk perubahan belum di-commit dan file untracked yang tidak sengaja dikecualikan. Status working tree dan keberadaan Git remote adalah kriteria khusus batch, bukan syarat `archive <path>` atau bukti bahwa isi lokal tersedia di tempat lain. Tolak penghapusan jika metadata Git yang diperlukan berada di luar snapshot, misalnya pada linked Git worktree yang tidak didukung.
- **Pengecualian:** lewati dependensi dan cache yang dapat dibuat ulang (misalnya `node_modules/` dan `.next/cache/`) saat packing, tanpa mengubah sumber saat packing. File tracked tidak boleh hilang karena aturan pengecualian; jangan mengabaikan semua isi `vendor/`, `build/`, atau `dist/` hanya karena namanya. Tampilkan aturan tambahan pengguna pada review. Jangan membuang file lokal yang tidak dapat dibuat ulang secara diam-diam. Jangan ikuti symlink saat membaca isi proyek.
- **Format:** satu `tar.zst` per snapshot dengan kompresi cepat sebagai default. Ukur waktu packing dan ukuran hasil pada proyek representatif untuk menentukan level default. Manifest berversi menyimpan ID unik, nama proyek, lokasi sumber yang bisa dipetakan kembali, tanggal, ukuran arsip, SHA-256, dan aturan pengecualian. Jangan gunakan nama proyek sebagai ID unik.
- **Penyimpanan:** remote adalah sumber kebenaran untuk daftar arsip. File lokal sementara dipakai untuk packing, verifikasi, dan retry, bukan sebagai penyimpanan arsip kedua. Setelah upload gagal, artefak yang masih utuh dapat dipakai ulang; aplikasi harus menjelaskan lokasi dan cara membersihkannya. Manifest yang dapat dibaca dari remote menandai arsip siap restore. Unggahan parsial tidak boleh muncul sebagai arsip siap pakai.
- **Kerahasiaan:** arsip bisa memuat konfigurasi sensitif dan riwayat Git. Jelaskan bahwa checksum tidak mengenkripsi data; dokumentasikan penggunaan remote privat dan opsi `rclone crypt` untuk enkripsi sisi klien. Jangan tampilkan kredensial atau isi file dalam log. Aturan pengecualian bukan pengganti enkripsi atau kontrol akses.

### Archive: verifikasi sebelum menghapus

1. Tampilkan hasil `plan` dan minta persetujuan untuk sumber serta tujuan yang spesifik. Periksa akses remote dan ruang kerja lokal sebelum packing.
2. Buat artefak sementara, periksa bahwa formatnya dapat dibaca, dan hitung SHA-256 sambil membuat artefak.
3. Unggah ke ID baru. Verifikasi byte remote terhadap SHA-256; bila backend tidak menyediakan hash yang setara, baca kembali artefak remote untuk menghitungnya. Ukuran sama atau exit code rclone sukses bukan bukti integritas.
4. Publikasikan dan baca kembali manifest dari remote. Pastikan manifest menunjuk ke payload terverifikasi dan arsip bisa ditemukan oleh jalur `list`/`restore`.
5. Hapus sumber hanya jika pengguna menyetujui penghapusan dan sumber masih sesuai dengan snapshot serta path yang disetujui. Penguncian antarproses aplikasi tidak menghentikan editor atau proses lain. Jika sumber sedang digunakan, berubah, atau tidak bisa dipastikan aman pada tahap akhir, pertahankan sumber dan laporkan **arsip terverifikasi, sumber tidak dihapus**.

Kegagalan packing, upload, verifikasi, atau publikasi manifest tidak boleh memicu penghapusan. Bila proses berhenti setelah arsip siap, status arsip dan status sumber harus bisa dibedakan. Jika penghapusan sudah dimulai tetapi gagal sebagian, laporkan bahwa sumber mungkin tidak utuh dan berikan ID arsip yang bisa dipulihkan; jangan melaporkan sukses penuh.

### Restore dan delete

Restore mengunduh payload, memeriksa checksum terhadap manifest, lalu mengekstrak ke lokasi staging. Tolak entri yang dapat menulis ke luar staging, termasuk traversal path dan penggunaan link untuk keluar dari lokasi ekstraksi. Pertahankan struktur, permission yang didukung, symlink yang aman, dan metadata Git yang dijanjikan. Publikasikan hasil hanya setelah ekstraksi selesai dan lokasi tujuan dipastikan tidak akan tertimpa. Gunakan lokasi asal jika aman dan tersedia; jika tidak, minta lokasi lain dengan `--to`. File yang dikecualikan, seperti `node_modules/`, dibuat ulang melalui tool proyek, bukan oleh `restore`.

Restore tidak menghapus arsip. `delete` menampilkan ID, nama, dan remote sebelum konfirmasi, lalu hanya menghapus objek milik ID tersebut. Kegagalan parsial dilaporkan dan dapat dicoba ulang. Jika proyek asli telah dihapus, remote mungkin menyimpan satu-satunya salinan; dokumentasikan versioning dan retensi jika backend mendukungnya.

## Migrasi dari skrip Bash

Impor membaca direktori `items/` dan manifest JSON lama dari `/Volumes/EXTERNAL/Project-Archive` atau path yang ditentukan. Terapkan kebijakan packing dan verifikasi baru tanpa menjalankan `restore` lama, tanpa mengembalikan proyek ke `~/Project`, dan tanpa menghapus data dari disk eksternal. Hasil impor mencatat hubungan ID lama ke ID baru agar pengulangan bisa melaporkan item yang sudah berhasil diimpor.

Uji satu proyek terlebih dahulu: impor, pastikan muncul di daftar remote, lalu restore ke direktori terpisah dan cocokkan data yang dijanjikan. Setelah hasil uji diterima, lanjutkan sisanya. Penghapusan arsip lama bukan bagian dari migrasi otomatis.

## Kriteria penerimaan rilis pertama

- [ ] Proyek dengan `.git`, tracked file di direktori yang biasanya dikecualikan, perubahan belum di-commit, file untracked, dan `node_modules/` dapat diarsipkan. Restore mempertahankan data Git dan data kerja yang dijanjikan, tetapi tidak mengembalikan dependensi yang dikecualikan.
- [ ] Pengarsipan normal menghapus sumber hanya setelah payload remote dan manifest terverifikasi; `--keep-source` tidak menghapusnya. Kesalahan upload, checksum, atau manifest serta perubahan sumber sebelum penghapusan mempertahankan sumber.
- [ ] Arsip bisa ditemukan dan dipulihkan dari mesin tanpa state lokal sebelumnya, cukup dengan akses ke remote. Restore tidak menimpa tujuan, tidak menulis di luar staging, dan tidak menghapus payload remote.
- [ ] TUI dan CLI memakai aturan yang sama untuk konfirmasi, kelayakan penghapusan, dan hasil operasi. TUI membedakan ukuran aktual dari estimasi dan membedakan arsip kosong dari remote tidak tersedia.
- [ ] Satu fixture format lama berhasil diimpor dan dipulihkan dari remote tanpa perubahan pada file lama. Impor ulang tidak membuat duplikat untuk item yang sudah berhasil.
- [ ] Alur archive dan restore diuji dengan rclone sungguhan pada remote uji, termasuk jalur verifikasi saat hash yang setara tidak tersedia. Klaim dukungan S3 dan Google Drive didasarkan pada uji di masing-masing backend, bukan hanya remote lokal.
- [ ] Rilis publik menyertakan binary macOS dan Linux, lisensi open source yang dipilih sebelum publikasi, serta dokumentasi konfigurasi, pengecualian, verifikasi, restore, migrasi, dan risiko satu-satunya salinan di remote.
