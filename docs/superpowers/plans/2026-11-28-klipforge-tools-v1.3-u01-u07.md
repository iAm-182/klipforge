# KlipForge Tools v1.3 — Rencana Perubahan Kode (U-01 s.d. U-07)

**Tanggal:** 2026-11-28  
**Status:** `NEEDS INPUT` — Menunggu persetujuan tertulis Operator (Aturan Keras #1) sebelum mengubah satu baris kode pun.  
**Dokumen Induk:** `klipforge-improve-gabungan-siap-paste.md` (v1.2a + Appendix v1.2b) + `prompt-update-klipforge-tools-v1.3.md`  
**Dokumen Paralel Selesai (Tanpa Kode):** [publish-engine-u06.md](file:///E:/klipforge/docs/superpowers/publish-engine-u06.md) (U-06)

---

## 0. Laporan Wajib: Selisih Commit Live vs Prompt (§0)

* **Prompt v1.3 menyebut:** `@8db318c`.
* **Keadaan aktual `[VERIFIED]`:** Repo lokal `E:\klipforge` dan engine live **InstaBox Cloud** (`klipforge.service` `active`) berada di **`6df8298`** (**10 commit di depan `8db318c`**).
* **Yang sudah ada di `6df8298` (tidak perlu dibangun ulang):**
  * P0 `I-02` `GET /api/inventory` + snapshot InstaBox
  * P0 `I-03` `GET /api/publishable` + Owner/QC manual-only `POST /api/jobs/{id}/mark-posted`
  * P0 `I-04` Atomic `data/views_ledger.json` + v1.2a H1 flags, cohort, confounders, adaptive ramai
  * P0 `I-05` Score-Ban Guardrail (`409 Conflict`, `internal/analyzer/virality.go` BEKU)
  * Human-Friendly Cutter (`HH:MM:SS`, Mark In/Out, Transcript Browser, proven `16:9` preset)
  * `THIRD-PARTY-NOTICES.md` (register lisensi clean-room)
  * `yt-dlp 2026.11.23` + `--remote-components ejs:github` + pesan error cookie refresh
* **Catatan akses HomeServer Fallback (`100.121.161.10`):** Saat audit 28 Nov 23:02 WIB, SSH dari PC lokal mengembalikan `Permission denied` pada koneksi TCP (Tailscale lokal kemungkinan perlu aktif/reconnect saat fase deploy nanti).
* **Batasan yang tetap dipatuhi 100%:**
  * `internal/analyzer/virality.go` dan `cloudflare/src/index.js` **TIDAK DISENTUH**.
  * Posting tetap **100% manual oleh Owner** — nol auto-post / auto-schedule.
  * Resep render terbukti (§2) **TIDAK DIUBAH**.
  * P2 (`I-11..I-16`) tetap **TERKUNCI**.
  * Nol copy kode KnowClip (AGPLv3) atau repo NONCOMMERCIAL.
  * Nol approve/reject/publish/hapus klip atau ubah `reviewStatus`.

---

## 1. Ringkasan Rencana Per Item (U-01 → U-07)

| Item | Prioritas | Root Cause `[VERIFIED]` | Status Gate |
|---|---|---|---|
| **U-01** | P0 | `GrabPreviewFrame` (`client.go:370-384`) diam-diam download `thumbnailURL` (poster) dan return `nil` saat FFmpeg seek gagal/stream URL expired; `handleGrabFrame` (`server.go:1546-1561`) tidak refresh stream URL. | Tunggu GO |
| **U-02** | P0 | Route `GET /api/jobs/{id}/download` tidak terdaftar (`server.go:346` hanya punya `/api/jobs/{id}/video`); belum ada `410 Gone` + `purgedAt`. | Tunggu GO |
| **U-03** | P0 | `writeJSON` (`server.go:519-523`) memanggil `WriteHeader` sebelum encode JSON (kirim chunked tanpa `Content-Length` → rawan `IncompleteRead` via proxy); POST render/post-edit belum idempotent dalam jendela 60s. | Tunggu GO |
| **U-04** | P1 | `EnqueuePostEdit` (`worker.go:392`) copy `srcJob.Compliance` (`WatermarkApplied: false` pada clean render) dan `processPostEditJob` (`worker.go:1375-1395`) tidak pernah set `WatermarkApplied = true` walau `wmCfg != nil`. | Tunggu GO |
| **U-05** | P1 | `CleanupStorage` (`store.go:630`) sudah skip `approved`, tapi (a) `delete(s.jobs, id)` menghapus jejak `purgedAt` sehingga U-02 tak bisa return `410`; (b) tidak ada perlindungan arsip/peringatan tanggal purge di API & UI; (c) butuh keputusan opsi retensi `approved`. | Tunggu GO + Pilih Opsi |
| **U-06** | P1 | Kode publish (`youtube.go`, `instagram.go`, `sau.go`) sudah ada; 0 akun OAuth tersimpan di InstaBox. | **DOKUMEN SELESAI** (tanpa kode) |
| **U-07** | P1 | `storyboard.go:298-300` diam-diam membuang frame gagal tanpa error tile & tanpa cek MD5 duplikat; belum ada endpoint `GET /api/projects/{id}/frames`. | Terkunci di belakang U-01, Tunggu GO |

---

## 2. Detail Rencana Perubahan, Risiko & Rollback

### U-01 — `grab-frame` Anti-Poster & Stream Auto-Refresh (P0)

* **Akar Masalah `[VERIFIED]`:**
  1. `internal/youtube/client.go:350-386` (`GrabPreviewFrame`): saat `ffmpeg -ss <seek> -i <streamURL>` gagal atau timeout 18s, fungsi langsung mengunduh `thumbnailURL` (key-art/poster) ke `destJPG` lalu mengembalikan `nil`.
  2. `internal/server/server.go:1540-1567` (`handleGrabFrame`): tidak mengecek `pathExists(proj.LocalVideoPath)`, tidak me-refresh `cs.StreamURL` yang kedaluwarsa, tidak mencatat MD5/hasil, dan menulis langsung ke `preview.jpg` (non-atomic).
* **File & Fungsi yang Diubah:**
  * `internal/youtube/client.go` — Tambah `GrabFrameResult` (`Bytes`, `MD5`, `IsPoster`, `Source`, `ErrReason`) dan fungsi `GrabVideoFrameStrict(ctx, streamURL, seekSec, destJPG)` (atomic `.tmp.jpg` → rename, validasi `size > 1024`, hitung MD5, **NOL fallback thumbnail**). Pertahankan `GrabPreviewFrame` untuk thumbnail awal project (`server.go:1092`) agar kompatibel penuh.
  * `internal/server/server.go` — Ubah `handleGrabFrame` (`L1527-1568`):
    1. Jika `proj.LocalVideoPath != "" && pathExists(proj.LocalVideoPath)` → pakai `GrabFrameFromLocalFile` (atomic + MD5).
    2. Else pakai `GrabVideoFrameStrict` dengan `cs.StreamURL`; bila gagal, **refresh sekali** via `s.YT.FetchMetadata` (atau `ResolveStreamPair` HLS fallback jika `meta.StreamURL` gagal di seek jauh seperti `6005s` pada project #4!) lalu retry.
    3. Jika tetap gagal → return **`HTTP 422 Unprocessable Entity`**:
       `{"error": "no_frame_at_seek", "isPoster": false, "projectId": "...", "seekSec": ..., "detail": "..."}` — **JANGAN pernah 200 dengan poster**.
    4. Jika berhasil → return **`HTTP 200`**:
       `{"url": "/api/projects/{id}/preview-frame?t=...", "isPoster": false, "md5": "...", "bytes": ..., "seekSec": ..., "source": "local|stream|hls_refresh"}`.
    5. Log server per panggilan via `s.Broker.Log("grab-frame", ...)`: `projectId`, `seekSec`, `result` (`frame|error`), `md5`, `bytes`.
  * `internal/youtube/client_test.go` & `internal/server/v13_u01_u07_test.go` — Unit test: (a) 2 seek beda 15s menghasilkan MD5 berbeda; (b) stream gagal mengembalikan `422 no_frame_at_seek` (bukan poster `thumbnailURL`).
* **Risiko:**
  * Klien/UI lama yang mengharapkan `grab-frame` selalu 200 (walau poster) akan melihat HTTP 422 jika seek benar-benar tidak dapat di-decode. Mitigasi: UI Studio menampilkan toast error yang jelas (`"Frame gagal diambil di detik ini"`), sementara `preview.jpg` lama tidak ditimpa.
* **Rollback:** `git revert <commit-U01>` (atau checkout `internal/youtube/client.go` & `internal/server/server.go` dari `6df8298`), rebuild & restart `klipforge.service`.

---

### U-02 — Endpoint Download Output MP4 `GET /api/jobs/{id}/download` (P0)

* **Akar Masalah `[VERIFIED]`:**
  * `internal/server/server.go:346` hanya punya `GET /api/jobs/{id}/video`. `GET /api/jobs/{id}/download` mengembalikan `404`, dan file yang sudah ter-purge juga mengembalikan `404` polos tanpa tanggal purge.
* **File & Fungsi yang Diubah:**
  * `internal/model/types.go` — Tambah `PurgedAt *time.Time json:"purgedAt,omitempty"` dan `PurgeReason string json:"purgeReason,omitempty"` di struct `RenderJob`.
  * `internal/server/server.go`:
    * Daftarkan `mux.HandleFunc("GET /api/jobs/{id}/download", s.handleDownloadJobOutput)`.
    * Verifikasi `isAgentAllowed` (`L408`) dan `internal/server/team.go` (`isAllowedForRole`) mengizinkan `GET /api/jobs/{id}/download` untuk `X-Agent-Key`, `X-Access-Key`, dan `X-Engine-Token` (tanpa auth tetap ditolak `401` oleh `authMiddleware`).
    * Implementasi `handleDownloadJobOutput`:
      1. Job tidak ditemukan → `404`.
      2. `job.PurgedAt != nil` ATAU (`job.Status == "done"` && `job.OutputPath != ""` && `!pathExists(job.OutputPath)`) → **`410 Gone`** JSON `{"error": "output_purged", "jobId": ..., "purgedAt": "...", "purgeReason": "..."}`.
      3. Job belum `done` / belum punya `OutputPath` → `409 Conflict`.
      4. File ada → buka handle file (`os.Open`), set `Content-Type: video/mp4`, `Content-Disposition: attachment; filename="<safe>.mp4"`, `Cache-Control: private, no-store`, lalu `http.ServeContent(w, r, safeName, fi.ModTime(), f)` (otomatis `Content-Length` tepat + `Accept-Ranges: bytes` + `206 Partial Content` untuk resume 161 MB+).
  * `internal/server/p0_ops.go` — Tambah `DownloadURL: "/api/jobs/" + j.ID + "/download"` pada item `/api/publishable` (non-breaking additive field).
  * `internal/server/v13_u01_u07_test.go` — Test: `401` tanpa auth, `200` + exact SHA256 match + `Content-Disposition: attachment`, `206` Range resume, `410 Gone` + `purgedAt` untuk job ter-purge.
* **Risiko:** Sangat rendah (endpoint baru additive, auth middleware identik dengan `/api/jobs/{id}/video`).
* **Rollback:** `git revert <commit-U02>`, rebuild & restart.

---

### U-03 — Stabilitas Respons Besar (`Content-Length` + Timeout) & POST Idempotency 60s (P0)

* **Akar Masalah `[VERIFIED]`:**
  1. `internal/server/server.go:519-523` (`writeJSON`): memanggil `w.WriteHeader(status)` sebelum `json.NewEncoder(w).Encode(data)` → mengirim chunked transfer tanpa `Content-Length` untuk respons besar (>2 KB), memicu `IncompleteRead` pada klien `urllib` lewat proxy Cloudflare/InstaBox.
  2. `main.go:42-46`: `http.Server` belum mengatur `IdleTimeout` eksplisit dan `WriteTimeout: 0`.
  3. `internal/server/board.go:182` (`handleJobPeek`): memakai `http.ServeFile` pada path yang bisa dioverwrite; lebih aman buka file + `http.ServeContent` (dengan `Content-Length` eksplisit) + atomic write di `worker.go`.
  4. `handleRenderSingle` (`server.go:1858`), `handlePostEditJob` (`server.go:1951`), `handleRenderCompile` (`server.go:1342`), `handleEditScript` (`editscript.go`): belum ada deduplikasi retry POST dalam jendela 60 detik → jika respons terputus setelah job masuk antrean, retry membuat job duplikat.
* **File & Fungsi yang Diubah:**
  * `internal/server/server.go`:
    * Ubah `writeJSON`: `json.Marshal(data)` dulu ke buffer, tambah `\n`, set `w.Header().Set("Content-Length", strconv.Itoa(len(b)))`, baru `w.WriteHeader(status)` + `w.Write(b)`.
    * Tambah `idempotency *idempotencyCache` di struct `Server` (diinisialisasi di `server.New`).
  * `internal/server/idempotency.go` (file baru, clean-room):
    * Cache in-memory ber-mutex dengan TTL **60 detik** + pruning otomatis.
    * Kunci deduplikasi: `principal.ID + "|" + method + "|" + path + "|" + sha256(rawBody)` (atau header eksplisit `Idempotency-Key` jika dikirim klien).
    * Helper `lookupOrStoreJob(key, fn)`: jika key cocok dalam 60s DAN job yang tercatat masih ada di Store dengan status bukan `error`/`canceled` → return job lama dengan `HTTP 202` + header `X-Idempotent-Replay: true` (TIDAK buat job kedua!).
  * `internal/server/server.go` (`handleRenderSingle`, `handlePostEditJob`, `handleRenderCompile`) & `internal/server/editscript.go` (`handleEditScript`):
    * Baca body sekali (`io.ReadAll` dengan `MaxBytesReader` 2 MB), cek idempotency cache sebelum enqueue.
  * `internal/server/board.go` (`handleJobPeek`):
    * Gunakan `os.Open` + `fi.Stat()` + `http.ServeContent` sehingga `Content-Length` selalu tepat.
  * `main.go:42-46`:
    * Set `IdleTimeout: 120 * time.Second`, `WriteTimeout: 0` (eksplisit untuk streaming MP4 besar & SSE `/api/events`), `MaxHeaderBytes: 1 << 20`.
  * `internal/server/v13_u01_u07_test.go`:
    * Test `Content-Length` header selalu hadir pada `GET /api/jobs?summary=1&limit=15` dan `GET /api/jobs/{id}/peek`.
    * Test retry `POST /api/jobs/render` dan `POST /api/jobs/{id}/post-edit` dengan body identik dalam 60s → 1 job saja (`id` sama + `X-Idempotent-Replay: true`), dan setelah TTL / body berbeda → buat job baru.
    * Verifikasi live: 20× `GET /api/jobs?summary=1&limit=15` + 20× `GET /api/jobs/{id}/peek` via Python `urllib` dengan **0 `IncompleteRead`**.
* **Risiko:**
  * Jika Operator memang sengaja ingin me-render klip dengan parameter **100% identik** dua kali dalam <60 detik (jarang sekali), request kedua akan mengembalikan job pertama. Mitigasi: klien/UI bisa kirim header `Idempotency-Key` unik atau tunggu >60s, dan jika job pertama di-cancel/error, cache langsung dilewati.
* **Rollback:** `git revert <commit-U03>`, rebuild & restart.

---

### U-04 — Perbaikan `watermarkOk` False Negative pada Post-Edit (P1)

* **Akar Masalah `[VERIFIED]` di kode & live InstaBox `data/jobs.json`:**
  1. `internal/renderer/worker.go:392` (`EnqueuePostEdit`): menyalin `comp := srcJob.Compliance` (di resep 2-langkah, `srcJob` adalah clean render dengan `WatermarkApplied: false`).
  2. `internal/renderer/worker.go:1286-1398` (`processPostEditJob`): berhasil resolve `wmCfg` dan menempelkan watermark di FFmpeg, tapi saat `Store.UpdateJob` (`L1375-1395`) **tidak pernah mengeset `j.Compliance.WatermarkApplied = true`**.
  3. Terbukti di 5 job post-edit live InstaBox (`edit-1795878321645720538-88`, `edit-1795876882495690388-83`, `edit-1795872960371706850-77`, `edit-1795872446725825466-72`, `edit-1795663727004939615-51`): semuanya punya `postEditOpts.watermark.enabled = true`, tapi `compliance.watermarkApplied = false`.
* **File & Fungsi yang Diubah:**
  * `internal/renderer/worker.go`:
    * Di `EnqueuePostEdit` (`L392-395`): resolve apakah `opts.Watermark != nil && opts.Watermark.Enabled` memiliki file watermark valid (dari `opts.Watermark.FilePath` di `AssetsDir` atau `camp.Watermark.FilePath`); bila ya, set `comp.WatermarkApplied = true` dan bersihkan warning watermark lama.
    * Di `processPostEditJob` (`L1375-1395`): saat selesai (`done`), set `j.Compliance.WatermarkApplied = j.Compliance.WatermarkApplied || (wmCfg != nil)` dan bila `outroCfg != nil`, set `j.Compliance.OutroApplied = true` dan `j.Compliance.OutroClean = true`.
  * `internal/server/publish.go` (`buildPublishKitForJob`, `L179`) & `internal/server/p0_ops.go` (`handleListPublishable`, `L442`):
    * Tambah helper `effectiveWatermarkApplied(job *model.RenderJob, camp *model.Campaign) bool`: return `true` jika `job.Compliance.WatermarkApplied` ATAU (`job.JobType == "post_edit"` && `job.Status == "done"` && `job.PostEditOpts != nil` && `job.PostEditOpts.Watermark != nil` && `job.PostEditOpts.Watermark.Enabled`).
    * Efek langsung: semua job post-edit 28 Nov yang sudah selesai otomatis melaporkan `watermarkOk: true` dan `readyToPost: true` tanpa memodifikasi `reviewStatus` apa pun!
  * `internal/server/v13_u01_u07_test.go` — Unit test clean render (`watermarkOk: false`) → post-edit custom watermark (`watermarkOk: true`, `readyToPost: true`) + backfill test untuk job post-edit existing.
* **Risiko:** Nol — tidak mengubah render FFmpeg, hanya memperbaiki metadata compliance & checklist.
* **Rollback:** `git revert <commit-U04>`, rebuild & restart.

---

### U-05 — Perlindungan Klip `approved` dari Purge + Transparansi Tanggal Purge & Arsip (P1)

* **Keadaan Aktual `[VERIFIED]`:**
  * `internal/store/store.go:630` (`CleanupStorage`) **sudah** punya `if j.ReviewStatus == "approved" { continue }` dan hanya berjalan saat tombol/API `POST /api/storage/cleanup` dipanggil (tidak ada auto-purge diam-diam).
  * **Celah yang masih ada:**
    1. Saat cleanup menghapus klip lama non-approved, `delete(s.jobs, id)` menghapus record job sehingga U-02 tidak bisa mengembalikan `410 Gone + purgedAt`.
    2. Tidak ada setting eksplisit `approvedRetentionDays` (default `0` = dilindungi permanen) maupun flag `archived` / `pinned`.
    3. Dashboard & API tidak menampilkan tanggal estimasi purge (`purgeEligibleAt`) atau badge perlindungan `approved`, serta belum ada tombol arsip/unduh cepat sebelum purge.
* **Usulan Opsi (Rekomendasi: Opsi (c) — Keduanya, tetap pertahankan default `outputRetentionDays = 3` untuk non-approved):**
  * `internal/model/types.go`:
    * `AppSettings`: tambah `ApprovedRetentionDays int json:"approvedRetentionDays"` (default `0` = **kebal purge permanen**; bisa diatur mis. `30` hari jika owner mau).
    * `RenderJob`: tambah `Archived bool json:"archived,omitempty"`, `PurgedAt *time.Time json:"purgedAt,omitempty"`, `PurgeReason string json:"purgeReason,omitempty"`.
    * `JobSummary`: tambah `Archived bool`, `PurgedAt *time.Time`, `PurgeEligibleAt *time.Time`, `PurgeProtected bool`.
  * `internal/store/store.go` (`CleanupStorage`, `L611-649`):
    * Skip semua job dengan `j.Archived == true`.
    * Untuk `j.ReviewStatus == "approved"`: skip permanen jika `ApprovedRetentionDays <= 0`; bila `ApprovedRetentionDays > 0`, hanya purge jika umur > `ApprovedRetentionDays`.
    * Untuk job non-approved yang melewati `olderThanDays` (default tetap 3 hari): hapus file MP4/peek/draft, lalu tandai `j.PurgedAt = &now`, `j.PurgeReason = "retention"`, `j.OutputPath = ""` (pertahankan record tombstone agar `GET /api/jobs/{id}/download` mengembalikan `410 Gone` + `purgedAt`).
  * `internal/server/server.go` & `internal/server/p0_ops.go`:
    * Tambah `POST /api/jobs/{id}/archive` (Owner/QC only) untuk toggle `archived: true/false` (kebal purge, tidak mengubah `reviewStatus`).
    * Sertakan `purgeEligibleAt`, `purgeProtected`, `archived`, `purgedAt` pada `GET /api/jobs`, `GET /api/publishable`, dan `GET /api/inventory`.
  * `web/index.html`, `web/app.js`, `web/styles.css` (dan sync `cloudflare/public/`):
    * Tampilkan badge tanggal purge (`Purge: DD MMM` / kuning jika <24 jam) atau `Dilindungi (Approved/Arsip)` di kartu Library & Review.
    * Tambah tombol 1-klik **Arsipkan (Kebal Purge)** + **Download MP4** (`/api/jobs/{id}/download`) di kartu job, plus input opsional `Retensi Klip Approved (Hari, 0=kebal purge)` di Pengaturan.
* **Risiko:** Rendah. Tidak menyentuh `reviewStatus`, tidak mengubah default retensi 3 hari untuk klip non-approved, dan tidak menghapus file apa pun secara otomatis saat deploy.
* **Rollback:** `git revert <commit-U05>`, rebuild, re-deploy static assets `cloudflare/public/`.

---

### U-06 — Dokumentasi & Audit Publish Engine (P1, Tanpa Kode)

* **Status:** **SELESAI** — lihat dokumen 1 halaman terpisah: [publish-engine-u06.md](file:///E:/klipforge/docs/superpowers/publish-engine-u06.md).
* **Ringkasan hasil:**
  * Engine sudah punya native Go **YouTube Data API v3** (resumable upload + analytics), **Instagram Graph API v21.0**, dan **TikTok `sau` sidecar**.
  * Di InstaBox saat ini ada **0 akun publish tersimpan** dan binary `sau` **belum terpasang**.
  * **Verdict pengganti n8n untuk YouTube:** **YA untuk Shorts / Unlisted / Private**, dengan 2 catatan penting: (1) `buildPublishKitForJob` masih memaksa suffix `" #Shorts"` pada judul (perlu diperhatikan untuk video 16:9 landscape) & belum ada `thumbnails.set`; (2) Google OAuth app yang belum verified audit Google mengunci upload API menjadi `private` (sama saja di n8n maupun di KlipForge).

---

### U-07 — Verifikasi Frame ala Agen: Storyboard Anti-Poster + `GET /api/projects/{id}/frames` (P1, Terkunci di Belakang U-01)

* **Akar Masalah `[VERIFIED]`:**
  1. `internal/renderer/storyboard.go:295-314`: frame yang gagal diekstrak diam-diam di-skip (`continue`), tanpa error cell dan tanpa pelaporan MD5/duplikasi.
  2. Belum ada endpoint ringan `GET /api/projects/{id}/frames?start=&end=&n=` untuk memverifikasi `n` frame asli dalam 1 window sebelum render.
* **File & Fungsi yang Diubah (dikerjakan SETELAH U-01 lulus):**
  * `internal/renderer/storyboard.go`:
    * Tambah field di `StoryboardFrame`: `OK bool`, `IsOriginal bool`, `MD5 string`, `Bytes int64`, `Error string`.
    * Tambah field di `StoryboardResult`: `FailedCount int`, `UniqueFrameCount int`, `DuplicateFramesDetected bool`.
    * Bila 1 sel gagal diekstrak → render **error cell eksplisit** (`"FRAME GAGAL @ MM:SS"` di latar gelap — **JANGAN pernah isi poster**) sehingga layout grid tidak bergeser dan agen langsung tahu sel mana yang gagal.
    * Hitung MD5 setiap raw frame SEBELUM overlay timestamp; set `DuplicateFramesDetected = true` bila semua frame OK memiliki MD5 identik pada rentang waktu >5 detik.
  * `internal/server/autoclip.go`, `internal/server/server.go`, `internal/server/team.go`, `internal/server/mcp.go`:
    * Tambah `GET /api/projects/{id}/frames?start=<sec>&end=<sec>&n=<count>&includeBase64=<0|1>` + `GET /api/projects/{id}/frames/{filename}` (akses `X-Agent-Key`, `X-Access-Key`, `X-Engine-Token`).
    * Menggunakan pipeline strict anti-poster dari U-01 (auto-refresh stream URL / HLS fallback jika perlu, **NOL fallback thumbnail**).
    * Kembalikan array `frames` dengan `seekSec`, `timeText`, `ok`, `isOriginal`, `isPoster: false`, `md5`, `bytes`, `imageUrl`, `error`, plus ringkasan `uniqueMd5Count`, `allDistinct`, `verified`.
    * Tambah MCP read-only tool `klipforge_get_frames` (total 30 MCP tools).
  * `internal/renderer/storyboard_test.go` & `internal/server/v13_u01_u07_test.go` — Unit test: (a) storyboard dengan frame gagal menghasilkan error cell + `failedCount: 1`; (b) `GET /api/projects/{id}/frames` pada video uji menghasilkan 3 MD5 berbeda (`allDistinct: true`, `verified: true`).
* **Risiko:** Rendah (additive pada respons JSON storyboard & endpoint baru).
* **Rollback:** `git revert <commit-U07>`, rebuild & restart.

---

## 3. Urutan Eksekusi Setelah Persetujuan Operator

1. `U-01` → unit test + verifikasi live pada project #4 (`proj-03qhcshfeMY-1795537068`, seek `6005..6044` + 20 call berturut-turut)
2. `U-02` → unit test + verifikasi live `GET /api/jobs/{id}/download` (SHA256 match + Range resume + `401` + `410`)
3. `U-03` → unit test + verifikasi live 20× `urllib` GET jobs & peek (0 `IncompleteRead`) + POST retry idempotency 60s
4. `U-04` → unit test + verifikasi live `publish-kit` pada 4 render 28 Nov (`watermarkOk: true`)
5. `U-05` → unit test + UI dashboard purge date/archive + verifikasi `approved` kebal purge
6. `U-07` → unit test + verifikasi live contact-sheet & `GET /api/projects/{id}/frames`
7. Deploy ke **InstaBox Cloud** (Primary) + **HomeServer** (Fallback, bila Tailscale aktif) + **Cloudflare Edge** (`cloudflare/public/` jika ada perubahan UI U-05, tanpa menyentuh `cloudflare/src/index.js`), lalu tulis laporan akhir 1 halaman.
