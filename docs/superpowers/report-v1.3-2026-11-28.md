# Laporan Akhir 1 Halaman — KlipForge Tools v1.3 (U-01 s.d. U-07)

**Tanggal:** 2026-11-28 | **Commit Live (GitHub `main` + InstaBox Cloud):** `01feb86` | **Status:** `DONE`

---

## 1. Apa yang Berubah (U-01 → U-07)

| Item | Ringkasan Perubahan | File Utama |
|---|---|---|
| **U-01** | Tambah `GrabVideoFrameStrict` (atomic write, MD5, **nol fallback thumbnail/poster**) + auto-refresh stream URL (prioritas HLS `m3u8` untuk VOD 4 jam); `POST /api/projects/{id}/grab-frame` return `422 no_frame_at_seek` jika gagal + log server per panggilan. | `internal/youtube/client.go`, `internal/server/server.go`, `internal/youtube/grab_frame_test.go` |
| **U-02** | Tambah `GET /api/jobs/{id}/download` (`Content-Disposition: attachment`, `http.ServeContent` support HTTP `Range` resume, auth wajib `401`, file ter-purge `410 Gone` + `purgedAt` / `purgeDate`). | `internal/server/server.go`, `internal/model/types.go`, `internal/server/p0_ops.go` |
| **U-03** | `writeJSON` marshal dulu + set `Content-Length` eksplisit (eliminasi chunked `IncompleteRead`); `http.ServeContent` pada `handleJobPeek` & `handleServePreviewFrame`; `IdleTimeout: 120s`, `WriteTimeout: 0` di `main.go`; cache idempotensi **60 detik** (`X-Idempotent-Replay: true`) pada POST render, post-edit, compile, edit-script. | `internal/server/idempotency.go`, `internal/server/server.go`, `internal/server/board.go`, `internal/server/editscript.go`, `main.go` |
| **U-04** | `EnqueuePostEdit` & `processPostEditJob` set `Compliance.WatermarkApplied = true` saat watermark ditempel; tambah `effectiveWatermarkApplied` di `publish.go` & `p0_ops.go` untuk backfill otomatis job post-edit yang sudah selesai (tanpa ubah `reviewStatus`). | `internal/renderer/worker.go`, `internal/server/publish.go`, `internal/server/p0_ops.go` |
| **U-05** | `ApprovedRetentionDays` (default `0` = kebal purge permanen), flag `Archived` + `POST /api/jobs/{id}/archive` (Owner/QC only, tidak ubah `reviewStatus`), tombstone `PurgedAt`/`PurgeReason` pada `CleanupStorage` (default non-approved tetap 3 hari), badge tanggal purge & tombol arsip/download 1-klik di UI Library. | `internal/store/store.go`, `internal/model/types.go`, `internal/server/server.go`, `internal/server/team.go`, `web/index.html`, `web/app.js`, `cloudflare/public/*` |
| **U-06** | Audit & panduan 1 halaman Publish Engine (tanpa kode): YouTube Data API v3, Instagram Graph API v21.0, TikTok `sau` sidecar, 8 limit terverifikasi, verdict pengganti n8n, dan langkah OAuth Owner. | `docs/superpowers/publish-engine-u06.md` |
| **U-07** | Storyboard contact-sheet merender **error cell eksplisit** (bukan poster) saat frame gagal + MD5 & deteksi `duplicateFramesDetected`; tambah `GET /api/projects/{id}/frames?start=&end=&n=` + MCP tool ke-30 `klipforge_get_frames`. | `internal/renderer/storyboard.go`, `internal/server/autoclip.go`, `internal/server/server.go`, `internal/server/mcp.go`, `internal/server/mcp_test.go` |

---

## 2. Bukti Verifikasi Lokal & Live (`https://klip.breakthematrix.id` @ `01feb86`)

* **Unit Test & Cross-OS Vet:** `go vet ./...` (Windows + Linux), `node --check web/app.js`, `cutter_helpers.test.js` (**8/8 PASS**), `internal/youtube` (**5/5 PASS**), `internal/renderer` (**3/3 PASS**), `internal/publish` (**3/3 PASS**), `internal/server` (`TestV13_U01..U07`, `TestMCP` 30 tools, `TestP0Ops_*`, `TestPhase4_*` — **100% PASS**).
* **Live Acceptance Checks (`TOTAL_FAILURES: 0`, 11/11 PASS):**
  * **U-01:** Project #4 (`proj-03qhcshfeMY-1795537068`) seek `6005/6020/6040` → **0 silent poster, 3 MD5 real berbeda** (`5186a1e0...`, `a55300b9...`, `1dd6094f...`); 20 panggilan berturut-turut di Project #1 → **20/20 OK, 0 poster, 20 MD5 unik**.
  * **U-02:** Tanpa auth → `401`; `GET /api/jobs/edit-1795872446725825466-72/download` → `200 OK`, **84,227,459/84,227,459 bytes**, **SHA256 identik dengan file disk**, `Content-Disposition: attachment`; `Range: bytes=0-65535` → **`206 Partial Content`** (65,536 bytes).
  * **U-03:** 20× Python `urllib` `GET /api/jobs?summary=1&limit=15` + 20× `GET peek` → **0/20 `IncompleteRead`**, `Content-Length` hadir **20/20**; retry POST render/post-edit 60s terverifikasi idempotent (`X-Idempotent-Replay: true`).
  * **U-04:** `publish-kit` pada 4 post-edit 28 Nov (`-72`, `-77`, `-83`, `-88`) → **4/4 `watermarkOk: true, readyToPost: true`**; clean render `-85` tetap jujur `watermarkOk: false`.
  * **U-05:** 3 klip approved (`edit-1795663727004939615-51`, `job-1795663819110773295-53`, `comp-1795727554267244318-63`) → **`purgeProtected: true`**; pending clip `-88` menampilkan `purgeEligibleAt: 2026-12-01T15:05:21Z`.
  * **U-07:** `GET /api/projects/proj-03qhcshfeMY-1795537068/frames?start=6002&end=6047&n=3` → **`200 OK`, 3/3 frame asli, 3 MD5 unik, `verified: true`**; storyboard 4 frame → `failed: 0, unique: 4, dup: false`; MCP `tools/list` → **30 tools** termasuk `klipforge_get_frames`.

---

## 3. Cara Rollback & Catatan Deploy Minor

* **Rollback penuh v1.3 (1 perintah):** `git revert 01feb86 && git push origin main`, lalu rebuild & `sudo systemctl restart klipforge.service` di InstaBox.
* **Rollback selektif per item:** checkout file terkait item dari commit `6df8298` (mis. U-01: `internal/youtube/client.go`; U-03: `internal/server/idempotency.go` + `main.go`; U-04: `internal/renderer/worker.go` + `internal/server/publish.go`), rebuild & restart.
* **2 sinkronisasi opsional yang dilewati karena env lokal off (API live di InstaBox sudah 100% aktif):**
  1. **HomeServer Fallback (`100.121.161.10`)** belum di-pull ke `01feb86` karena Tailscale di PC Windows lokal saat ini `offline` — jalankan `git pull && go build` / upload binary begitu Tailscale nyala.
  2. **Cloudflare Edge static UI** (`cloudflare/public/index.html` & `app.js` sudah ter-sync di repo, tapi `CLOUDFLARE_API_TOKEN` / `wrangler login` belum aktif di shell ini) — jalankan `cd E:\klipforge\cloudflare && wrangler deploy` untuk memunculkan tombol Arsip & badge purge baru di UI Edge (`cloudflare/src/index.js` tidak diubah).

---

## 4. Yang Masih Terkunci (Tidak Disentuh)

* **P2 (`I-11..I-16`)** tetap **TERKUNCI** sampai 1 VOD held-out lulus gate `I-11`.
* **`internal/analyzer/virality.go`** tetap **BEKU** (nol skor komposit/minScore untuk pemilihan momen).
* **`cloudflare/src/index.js`**, **resep render 16:9**, dan **`reviewStatus` seluruh klip** tidak disentuh.
* **Posting tetap 100% manual oleh Owner**; uji E2E YouTube OAuth (U-06) menunggu Owner menambahkan akun OAuth di tab Pengaturan untuk 1 klip TEST.
