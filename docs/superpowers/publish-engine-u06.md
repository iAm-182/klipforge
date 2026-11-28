# KlipForge Publish Engine — Audit & Panduan 1 Halaman (U-06)

**Tanggal Audit:** 28 Nov 2026 | **Commit Repo & Live InstaBox:** `6df8298`  
**Sumber Terverifikasi:** `internal/publish/youtube.go`, `instagram.go`, `sau.go`, `publish_test.go`, `internal/server/publish.go`, `web/index.html:1508-1566`, `web/app.js:2995-3080`

---

## 1. Platform yang Didukung & Mekanisme

| Platform | Implementasi | Kredensial yang Dibutuhkan | Status Live InstaBox (28 Nov) |
|---|---|---|---|
| **YouTube** (`youtube`) | Native Go **YouTube Data API v3** Resumable Upload (`uploadType=resumable&part=snippet,status`) + Analytics (`videos.list?part=statistics`) | `clientId`, `clientSecret`, `refreshToken` (Google Cloud OAuth2) | Kode siap; **0 akun tersimpan** |
| **Instagram Reels** (`instagram`) | Native Go **Meta Graph API v21.0** (`/{igUserId}/media` → poll `status_code` 12×2s → `/{igUserId}/media_publish` → `permalink`) | `igUserId`, `accessToken` (Long-Lived Token, akun Business/Creator + FB Page), `pageId` (opsional) | Kode siap; **0 akun tersimpan** |
| **TikTok** (`tiktok`) | Sidecar CLI `dreammis/social-auto-upload` (`sau upload --platform tiktok ...`) — **tidak** pakai TikTok Content Posting API | Binary `sau` di PATH / `Settings.sauPath` + profil sesi cookie (`sauAccount`) | Binary `sau` **belum terpasang** (`SAU_BIN: False`) |

---

## 2. Endpoint & Tempat Pengisian Kredensial di Dashboard

* **UI Dashboard (Owner-only):** Buka tab **Pengaturan** → kartu **"Akun Publish Multi-Platform (Owner)"** (`#publishAccountsCard`, `web/index.html:1508-1566`):
  * Pilih platform (`YouTube Shorts (OAuth2)` / `Instagram Reels (Graph API)` / `TikTok (sau Sidecar)`), isi **Nama Label Akun** + field OAuth sesuai platform, lalu klik **Simpan Akun Publish**.
* **API Routes (`internal/server/server.go:334-343`):**
  * `GET / POST / DELETE /api/publish/accounts` — **Owner-only** (`403` untuk `X-Agent-Key`, Clipper, QC). Daftar `GET` otomatis masking semua secret (hanya menampilkan `hasRefreshToken` / `hasAccessToken`).
  * `POST /api/jobs/{id}/publish-kit` — Generate & simpan copy TikTok/Shorts/Reels + SOP checklist (validasi kata terlarang campaign → `400`).
  * `POST /api/jobs/{id}/publish` — Eksekusi publish asinkron (`202 Accepted`), **WAJIB `reviewStatus == "approved"`** (`409 Conflict` jika belum disetujui QC/Owner) dan anti-duplikat (`409` jika sudah `publishing`/`published` di platform yang sama).
  * `POST /api/jobs/{id}/analytics/sync` — Tarik `viewCount`, `likeCount`, `commentCount` YouTube via `videos.list`.

---

## 3. Apa yang Di-post ke YouTube (`youtube.go:82-191` & `publish.go:392-475`)

* **File video:** Stream langsung dari disk (`job.OutputPath`, `Content-Type: video/mp4`, timeout 10 menit).
* **Title:** `kit.Shorts.Title` (maks 100 karakter; bisa dioverride via field JSON `title`).
* **Description:** `kit.Shorts.Description` (hook + moment tag + credit + hashtags; bisa dioverride via `caption`).
* **Tags:** Diambil dari token `kit.Shorts.Hashtags` (tanpa tanda `#`).
* **Category:** Hardcoded `categoryId: "20"` (**Gaming**).
* **Privacy & Schedule:** `privacyStatus` (`public` / `unlisted` / `private`, default `public`), `selfDeclaredMadeForKids: false`. Bila `scheduledAt` diisi di masa depan, otomatis set `privacyStatus: "private"` + `status.publishAt` (RFC3339).
* **Thumbnail:** **TIDAK di-post** (`thumbnails.set` belum ada).

---

## 4. Batas & Celah Penting yang Terverifikasi di Kode

1. **YouTube — Auto-append `" #Shorts"` paksa (`internal/server/publish.go:126-130`):** Jika judul tidak mengandung `#shorts`, `buildPublishKitForJob` **otomatis menambahkan `" #Shorts"`** — bahkan saat `req.Title` dioverride! Untuk video **16:9 landscape** (resep Windah saat ini), ini akan melabeli video landscape sebagai Shorts kecuali judul diedit di YouTube Studio atau kode diperbaiki nanti.
2. **YouTube — URL balikan hardcoded `/shorts/<id>` (`youtube.go:188`)** dan **`categoryId: "20"` (Gaming)** hardcoded.
3. **YouTube — Tidak ada custom thumbnail upload** (`thumbnails.set` belum diimplementasikan).
4. **YouTube — Batas resmi Google OAuth unverified app:** Project Google Cloud yang belum lulus audit verifikasi OAuth Google **akan dikunci otomatis ke `private`** oleh YouTube API (berlaku sama di KlipForge maupun di n8n!). Untuk `public` langsung via API, app Google Cloud harus verified — atau upload sebagai `private`/`unlisted` lalu flip ke `public` di YouTube Studio.
5. **YouTube — Tidak ada OAuth browser consent flow bawaan:** Owner harus menghasilkan `refresh_token` sekali secara manual (Google Cloud Console + OAuth Playground / script lokal) lalu paste ke Dashboard.
6. **YouTube — Single-shot PUT tanpa chunk resume** (`timeout 10 menit`, tanpa retry otomatis jika koneksi terputus di tengah file besar).
7. **Instagram — Hambatan Auth pada default `videoPublicUrl` (`publish.go:496`):** Meta Graph API menarik MP4 dari URL publik tanpa header auth, sedangkan default engine menunjuk `https://klip.breakthematrix.id/api/jobs/{id}/video` yang **terkunci `401 Basic Auth`** oleh Cloudflare Edge. Tanpa `videoPublicUrl` eksternal (mis. signed R2/S3 URL), upload Instagram akan gagal diambil Meta.
8. **TikTok — Sidecar `sau` belum terpasang** di InstaBox.

---

## 5. Verdict: Bisa Menggantikan n8n untuk YouTube?

**YA (bersyarat), untuk jalur upload manual dari dashboard — TIDAK perlu bangun workflow n8n baru atau bayar Postiz ($29/bln).**

* **Kenapa YA:** Engine Go sudah punya YouTube Data API v3 resumable upload, pertukaran `refresh_token` otomatis, human-approve gate (`409` sebelum QC approve), forbidden-word filter, pencatatan `PublishRecord`, dan sinkronisasi statistik views/likes/comments — semuanya native 0 biaya tambahan.
* **Kenapa BERSYARAT (2 catatan sebelum dipakai penuh untuk video 16:9):**
  1. Untuk klip **16:9 landscape**, perlu perbaikan kecil (di luar scope U-06 tanpa kode) agar `buildPublishKitForJob` tidak memaksa suffix `" #Shorts"` bila aspect ratio `16:9`, plus opsi upload thumbnail bila dibutuhkan.
  2. Jika OAuth Google Cloud belum verified audit, YouTube API tetap mengunci upload menjadi `private` (sama saja jika pakai n8n) — jadi alur tercepat sebelum OAuth verified adalah **upload via engine sebagai `private`/`unlisted`** (hemat waktu upload 100+ MB dari PC lokal), lalu cek thumbnail & klik **Publish** di YouTube Studio.

---

## 6. Status Uji E2E & Langkah Owner (STOP sesuai U-06)

Saat audit 28 Nov 2026, **`data/publish_accounts.json` belum ada di InstaBox (0 akun OAuth)**. Sesuai aturan U-06, uji E2E **STOP** sampai Owner menyiapkan akun OAuth untuk 1 klip **TEST** (bukan klip produksi):

1. Buka **Google Cloud Console** → buat/pilih project → aktifkan **YouTube Data API v3**.
2. Buat kredensial **OAuth 2.0 Client ID** (tipe *Web application* dengan redirect `https://developers.google.com/oauthplayground`, atau *Desktop app*) → simpan `Client ID` & `Client Secret`.
3. Tambahkan akun email channel YouTube kamu ke **Test Users** di OAuth Consent Screen.
4. Dapatkan `refresh_token` sekali lewat **OAuth 2.0 Playground** (centang *"Use your own OAuth credentials"*, pilih scope `https://www.googleapis.com/auth/youtube.upload` dan `https://www.googleapis.com/auth/youtube.readonly`, Authorize → Exchange authorization code for tokens).
5. Buka `https://klip.breakthematrix.id` → tab **Pengaturan** → kartu **Akun Publish Multi-Platform (Owner)** → pilih **YouTube Shorts (OAuth2)** → isi Label, Client ID, Client Secret, Refresh Token → klik **Simpan Akun Publish**.
6. Setelah akun tersimpan dan ada 1 klip **TEST** berstatus `approved`, kabari agar dilakukan 1 uji upload `privacyStatus: "private"` (tidak pernah menyentuh klip produksi).
