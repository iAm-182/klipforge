package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"klipforge/internal/deps"
	"klipforge/internal/events"
	"klipforge/internal/model"
	"klipforge/internal/store"
)

func setupV13TestServer(t *testing.T) (*Server, *store.Store, http.Handler, *model.TeamMember, *model.TeamMember) {
	t.Helper()
	dir, err := os.MkdirTemp("", "klipforge-v13-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		// Background audio synthesis may briefly hold a file handle on Windows; best-effort cleanup.
		_ = os.RemoveAll(dir)
	})
	st, err := store.NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	dep := deps.NewManager(dir)
	brk := events.NewBroker()
	srv := New(st, dep, brk)
	t.Cleanup(srv.Close)

	// Avoid MinFreeDiskGB tripping on low-disk Windows C: temp drives
	cfg := st.GetSettings()
	cfg.MinFreeDiskGB = 0.01
	cfg.OutputRetentionDays = 3
	cfg.ApprovedRetentionDays = 0
	_ = st.SaveSettings(cfg)

	qc := &model.TeamMember{
		ID:        "tm-qc-v13",
		Name:      "QC Reviewer",
		Role:      "qc",
		AccessKey: "kf-v13-qc-access-key-001",
		AgentKey:  "kf-v13-qc-agent-key-001",
		Enabled:   true,
		MaxActive: 3,
		CreatedAt: time.Now(),
	}
	clipper := &model.TeamMember{
		ID:        "tm-clipper-v13",
		Name:      "Clipper A",
		Role:      "clipper",
		AccessKey: "kf-v13-clip-access-key-001",
		AgentKey:  "kf-v13-clip-agent-key-001",
		Enabled:   true,
		MaxActive: 3,
		CreatedAt: time.Now(),
	}
	if err := st.SaveTeamMember(qc); err != nil {
		t.Fatalf("SaveTeamMember qc: %v", err)
	}
	if err := st.SaveTeamMember(clipper); err != nil {
		t.Fatalf("SaveTeamMember clipper: %v", err)
	}
	return srv, st, srv.Handler(), qc, clipper
}

func generateTestMP4(t *testing.T, dir string, durSec int) string {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg tidak tersedia di PATH")
	}
	out := filepath.Join(dir, "synthetic_test.mp4")
	cmd := exec.Command(ffmpegPath,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=5:duration="+strconv.Itoa(durSec),
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
		out,
	)
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed generating synthetic MP4: %v (%s)", err, string(raw))
	}
	return out
}

func TestV13_U01_GrabFrameNeverReturnsPosterAndLogsDistinctMD5(t *testing.T) {
	srv, st, h, _, _ := setupV13TestServer(t)

	// Fake thumbnail server (poster) — must NEVER be downloaded by handleGrabFrame!
	posterHits := 0
	posterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posterHits++
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(bytes.Repeat([]byte("P"), 4096))
	}))
	defer posterSrv.Close()

	// 1. Broken/missing source with valid ThumbnailURL -> MUST return 422 no_frame_at_seek (never 200 poster!)
	badProj := &model.Project{
		ID:           "proj-u01-bad",
		Title:        "Broken Seek Project",
		DurationSec:  120,
		ThumbnailURL: posterSrv.URL + "/poster.jpg",
		Status:       "ready",
	}
	_ = st.SaveProject(badProj)

	reqBad := httptest.NewRequest(http.MethodPost, "/api/projects/proj-u01-bad/grab-frame", bytes.NewBufferString(`{"seekSec":45}`))
	reqBad.Header.Set("X-Agent-Key", srv.AgentKey)
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on failed frame seek, got %d: %s", recBad.Code, recBad.Body.String())
	}
	if !strings.Contains(recBad.Body.String(), "no_frame_at_seek") {
		t.Fatalf("expected explicit no_frame_at_seek error, got %s", recBad.Body.String())
	}
	if posterHits != 0 {
		t.Fatalf("grab-frame MUST NEVER fetch thumbnailURL/poster, got %d hits", posterHits)
	}

	// 2. Real synthetic 20s MP4 -> 2 seeks 15s apart MUST return 200 with DIFFERENT MD5s & isPoster=false
	vidPath := generateTestMP4(t, t.TempDir(), 20)
	goodProj := &model.Project{
		ID:             "proj-u01-good",
		Title:          "Real Video Project",
		DurationSec:    20,
		LocalVideoPath: vidPath,
		ThumbnailURL:   posterSrv.URL + "/poster.jpg",
		Status:         "ready",
	}
	_ = st.SaveProject(goodProj)

	grab := func(sec float64) (string, bool) {
		body, _ := json.Marshal(map[string]float64{"seekSec": sec})
		req := httptest.NewRequest(http.MethodPost, "/api/projects/proj-u01-good/grab-frame", bytes.NewReader(body))
		req.Header.Set("X-Agent-Key", srv.AgentKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("grab-frame(%.1f) expected 200, got %d: %s", sec, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Content-Length") == "" {
			t.Fatalf("grab-frame response missing Content-Length header")
		}
		var out struct {
			MD5      string `json:"md5"`
			IsPoster bool   `json:"isPoster"`
			Bytes    int64  `json:"bytes"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode grab-frame: %v", err)
		}
		if out.MD5 == "" || out.Bytes <= 1024 {
			t.Fatalf("invalid frame metadata: %+v", out)
		}
		return out.MD5, out.IsPoster
	}

	md5A, posterA := grab(2)
	md5B, posterB := grab(17)
	if posterA || posterB {
		t.Fatalf("expected isPoster=false, got A=%v B=%v", posterA, posterB)
	}
	if md5A == md5B {
		t.Fatalf("expected distinct MD5s for seeks 15s apart, both returned %s", md5A)
	}
	if posterHits != 0 {
		t.Fatalf("expected 0 poster hits on good grab, got %d", posterHits)
	}
}

func TestV13_U02_DownloadJobOutput_AuthRangeHashAndPurged410(t *testing.T) {
	srv, st, h, _, _ := setupV13TestServer(t)

	payload := bytes.Repeat([]byte("KLIPFORGE-MP4-BYTES-0123456789ABCDEF"), 4096)
	wantHash := sha256.Sum256(payload)
	mp4Path := filepath.Join(t.TempDir(), "test_clip_output.mp4")
	if err := os.WriteFile(mp4Path, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	doneJob := &model.RenderJob{
		ID:            "job-u02-done",
		Title:         "Done Clip",
		Status:        "done",
		OutputPath:    mp4Path,
		OutputFile:    "test_clip_output.mp4",
		FileSizeBytes: int64(len(payload)),
		CreatedAt:     time.Now(),
	}
	_ = st.SaveJob(doneJob)

	purgedTime := time.Now().Add(-24 * time.Hour).UTC()
	purgedJob := &model.RenderJob{
		ID:          "job-u02-purged",
		Title:       "Purged Clip",
		Status:      "done",
		PurgedAt:    &purgedTime,
		PurgeReason: "retention",
		CreatedAt:   time.Now().Add(-5 * 24 * time.Hour),
	}
	_ = st.SaveJob(purgedJob)

	// (a) No auth -> 401 Unauthorized
	reqNoAuth := httptest.NewRequest(http.MethodGet, "/api/jobs/job-u02-done/download", nil)
	recNoAuth := httptest.NewRecorder()
	h.ServeHTTP(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", recNoAuth.Code)
	}

	// (b) Agent key -> 200 OK with exact bytes, Content-Disposition: attachment, and Content-Length
	reqOK := httptest.NewRequest(http.MethodGet, "/api/jobs/job-u02-done/download", nil)
	reqOK.Header.Set("X-Agent-Key", srv.AgentKey)
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 download, got %d: %s", recOK.Code, recOK.Body.String())
	}
	if cd := recOK.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, "test_clip_output.mp4") {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}
	if gotHash := sha256.Sum256(recOK.Body.Bytes()); gotHash != wantHash {
		t.Fatalf("download SHA256 mismatch: got %s want %s", hex.EncodeToString(gotHash[:]), hex.EncodeToString(wantHash[:]))
	}

	// (c) Range resume -> 206 Partial Content
	reqRange := httptest.NewRequest(http.MethodGet, "/api/jobs/job-u02-done/download", nil)
	reqRange.Header.Set("X-Engine-Token", srv.EngineToken)
	reqRange.Header.Set("Range", "bytes=0-31")
	recRange := httptest.NewRecorder()
	h.ServeHTTP(recRange, reqRange)
	if recRange.Code != http.StatusPartialContent || recRange.Body.Len() != 32 {
		t.Fatalf("expected 206 with 32 bytes, got code=%d len=%d", recRange.Code, recRange.Body.Len())
	}

	// (d) Purged job -> 410 Gone with purgedAt date
	reqGone := httptest.NewRequest(http.MethodGet, "/api/jobs/job-u02-purged/download", nil)
	reqGone.Header.Set("X-Agent-Key", srv.AgentKey)
	recGone := httptest.NewRecorder()
	h.ServeHTTP(recGone, reqGone)
	if recGone.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone for purged job, got %d: %s", recGone.Code, recGone.Body.String())
	}
	if !strings.Contains(recGone.Body.String(), purgedTime.Format("2006-01-02")) {
		t.Fatalf("expected purge date in 410 body, got %s", recGone.Body.String())
	}
}

func TestV13_U03_ContentLengthAndIdempotentPostRetry60s(t *testing.T) {
	srv, st, h, _, _ := setupV13TestServer(t)

	// Prepare project + verified candidate + peek frame
	peekPath := filepath.Join(t.TempDir(), "peek.jpg")
	_ = os.WriteFile(peekPath, bytes.Repeat([]byte{0xFF, 0xD8, 0xFF, 0xE0}, 256), 0o644)
	srcMP4 := filepath.Join(t.TempDir(), "src.mp4")
	_ = os.WriteFile(srcMP4, []byte("fake-mp4-data"), 0o644)

	proj := &model.Project{
		ID:          "proj-u03",
		Title:       "Idempotency VOD",
		DurationSec: 300,
		Status:      "ready",
	}
	_ = st.SaveProject(proj)

	existingJob := &model.RenderJob{
		ID:            "job-u03-src",
		ProjectID:     "proj-u03",
		Title:         "Existing Clip",
		Status:        "done",
		OutputPath:    srcMP4,
		OutputFile:    "src.mp4",
		PeekFramePath: peekPath,
		CreatedAt:     time.Now(),
	}
	_ = st.SaveJob(existingJob)

	// 1. 20x GET /api/jobs?summary=1&limit=15 and 20x GET /api/jobs/{id}/peek must ALL have exact Content-Length
	for i := 0; i < 20; i++ {
		r1 := httptest.NewRequest(http.MethodGet, "/api/jobs?summary=1&limit=15", nil)
		r1.Header.Set("X-Agent-Key", srv.AgentKey)
		w1 := httptest.NewRecorder()
		h.ServeHTTP(w1, r1)
		if w1.Code != http.StatusOK {
			t.Fatalf("iter %d jobs list failed: %d", i, w1.Code)
		}
		cl1, _ := strconv.Atoi(w1.Header().Get("Content-Length"))
		if cl1 != w1.Body.Len() || cl1 == 0 {
			t.Fatalf("iter %d jobs Content-Length mismatch: header=%d body=%d", i, cl1, w1.Body.Len())
		}

		r2 := httptest.NewRequest(http.MethodGet, "/api/jobs/job-u03-src/peek", nil)
		r2.Header.Set("X-Agent-Key", srv.AgentKey)
		w2 := httptest.NewRecorder()
		h.ServeHTTP(w2, r2)
		if w2.Code != http.StatusOK {
			t.Fatalf("iter %d peek failed: %d", i, w2.Code)
		}
		cl2, _ := strconv.Atoi(w2.Header().Get("Content-Length"))
		if cl2 != w2.Body.Len() || cl2 == 0 {
			t.Fatalf("iter %d peek Content-Length mismatch: header=%d body=%d", i, cl2, w2.Body.Len())
		}
	}

	// 2. Identical POST /api/jobs/render retry within 60s returns SAME job ID (no duplicate job!)
	renderPayload := `{"projectId":"proj-u03","title":"Clip Idem Test","startSec":10,"endSec":45}`
	postRender := func() (int, string, string) {
		req := httptest.NewRequest(http.MethodPost, "/api/jobs/render", bytes.NewBufferString(renderPayload))
		req.Header.Set("X-Engine-Token", srv.EngineToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var j model.RenderJob
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		return rec.Code, j.ID, rec.Header().Get("X-Idempotent-Replay")
	}

	c1, id1, rep1 := postRender()
	c2, id2, rep2 := postRender()
	if c1 != http.StatusAccepted || c2 != http.StatusAccepted {
		t.Fatalf("expected 202 on both render calls, got %d & %d", c1, c2)
	}
	if id1 == "" || id1 != id2 {
		t.Fatalf("expected identical job ID on retry within 60s, got id1=%q id2=%q", id1, id2)
	}
	if rep1 != "" || rep2 != "true" {
		t.Fatalf("expected X-Idempotent-Replay='' then 'true', got %q then %q", rep1, rep2)
	}

	// 3. Identical POST /api/jobs/{id}/post-edit retry within 60s returns SAME edit job ID!
	pePayload := `{"title":"Edited Idem","audioNorm":true}`
	postEdit := func() (int, string, string) {
		req := httptest.NewRequest(http.MethodPost, "/api/jobs/job-u03-src/post-edit", bytes.NewBufferString(pePayload))
		req.Header.Set("X-Agent-Key", srv.AgentKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var j model.RenderJob
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		return rec.Code, j.ID, rec.Header().Get("X-Idempotent-Replay")
	}
	ec1, eid1, erep1 := postEdit()
	ec2, eid2, erep2 := postEdit()
	if ec1 != http.StatusAccepted || ec2 != http.StatusAccepted || eid1 == "" || eid1 != eid2 || erep1 != "" || erep2 != "true" {
		t.Fatalf("post-edit idempotency failed: (%d,%s,%s) vs (%d,%s,%s)", ec1, eid1, erep1, ec2, eid2, erep2)
	}
}

func TestV13_U04_PostEditCustomWatermarkChecklistAndBackfill(t *testing.T) {
	srv, st, h, _, _ := setupV13TestServer(t)

	wmFile := filepath.Join(st.AssetsDir, "wm.png")
	_ = os.WriteFile(wmFile, []byte("fake-png-watermark"), 0o644)
	outroFile := filepath.Join(st.AssetsDir, "outro.mp4")
	_ = os.WriteFile(outroFile, []byte("fake-outro-mp4"), 0o644)

	camp := &model.Campaign{
		ID:             "camp-u04",
		Name:           "Windah GTA VI",
		Hashtags:       []string{"#windahbasudara", "#GTAVI"},
		SocialMentions: []string{"@windahbasudara"},
		Watermark:      model.WatermarkConfig{Enabled: true, FilePath: wmFile},
		Outro:          model.ClipAssetVideo{Enabled: true, FilePath: outroFile},
	}
	_ = st.SaveCampaign(camp)

	mp4 := filepath.Join(t.TempDir(), "clip.mp4")
	_ = os.WriteFile(mp4, []byte("mp4-bytes"), 0o644)

	// 1. Clean render (no watermark) -> watermarkOk MUST stay false
	cleanJob := &model.RenderJob{
		ID:         "job-u04-clean",
		CampaignID: "camp-u04",
		Title:      "Clean Render",
		Status:     "done",
		OutputPath: mp4,
		Compliance: model.ComplianceCheck{WatermarkApplied: false, OutroApplied: true, OutroClean: true},
		CreatedAt:  time.Now(),
	}
	_ = st.SaveJob(cleanJob)

	reqClean := httptest.NewRequest(http.MethodPost, "/api/jobs/job-u04-clean/publish-kit", bytes.NewBufferString(`{}`))
	reqClean.Header.Set("X-Agent-Key", srv.AgentKey)
	recClean := httptest.NewRecorder()
	h.ServeHTTP(recClean, reqClean)
	var cleanResp struct {
		PublishKit model.PublishKit `json:"publishKit"`
	}
	_ = json.Unmarshal(recClean.Body.Bytes(), &cleanResp)
	if cleanResp.PublishKit.Checklist.WatermarkOK {
		t.Fatalf("expected clean render without watermark to have watermarkOk=false")
	}

	// 2. Existing completed post-edit job (legacy compliance.watermarkApplied=false, postEditOpts.watermark.enabled=true)
	legacyEdit := &model.RenderJob{
		ID:           "edit-u04-legacy",
		JobType:      "post_edit",
		CampaignID:   "camp-u04",
		Title:        "Windah Lucia (Edit)",
		Status:       "done",
		ReviewStatus: "approved",
		OutputPath:   mp4,
		OutputFile:   "lucia_edit.mp4",
		PostEditOpts: &model.PostEditOptions{
			SourceJobID: "job-u04-clean",
			Watermark:   &model.WatermarkConfig{Enabled: true, CustomX: 0.375, CustomY: 0.0, Scale: 0.25, Opacity: 0.96},
		},
		Compliance: model.ComplianceCheck{WatermarkApplied: false, OutroApplied: true, OutroClean: true},
		CreatedAt:  time.Now(),
	}
	_ = st.SaveJob(legacyEdit)

	reqEdit := httptest.NewRequest(http.MethodPost, "/api/jobs/edit-u04-legacy/publish-kit", bytes.NewBufferString(`{}`))
	reqEdit.Header.Set("X-Agent-Key", srv.AgentKey)
	recEdit := httptest.NewRecorder()
	h.ServeHTTP(recEdit, reqEdit)
	if recEdit.Code != http.StatusOK {
		t.Fatalf("publish-kit failed: %d %s", recEdit.Code, recEdit.Body.String())
	}
	var editResp struct {
		PublishKit model.PublishKit `json:"publishKit"`
	}
	_ = json.Unmarshal(recEdit.Body.Bytes(), &editResp)
	if !editResp.PublishKit.Checklist.WatermarkOK || !editResp.PublishKit.Checklist.ReadyToPost {
		t.Fatalf("expected post-edit with custom watermark to report watermarkOk=true & readyToPost=true, got %+v", editResp.PublishKit.Checklist)
	}

	// 3. New EnqueuePostEdit with custom watermark immediately sets Compliance.WatermarkApplied = true
	newEdit, err := srv.Worker.EnqueuePostEdit(model.PostEditOptions{
		SourceJobID: "job-u04-clean",
		Watermark:   &model.WatermarkConfig{Enabled: true, CustomX: 0.375, Scale: 0.25},
	})
	if err != nil {
		t.Fatalf("EnqueuePostEdit: %v", err)
	}
	if !newEdit.Compliance.WatermarkApplied {
		t.Fatalf("expected newly enqueued post-edit with watermark to set Compliance.WatermarkApplied=true")
	}
}

func TestV13_U05_ApprovedAndArchivedProtectedFromPurgeWithTombstone(t *testing.T) {
	srv, st, h, qc, clipper := setupV13TestServer(t)
	tmp := t.TempDir()

	mkFile := func(name string) string {
		p := filepath.Join(tmp, name)
		_ = os.WriteFile(p, []byte("mp4-video-content-"+name), 0o644)
		return p
	}
	oldTime := time.Now().Add(-10 * 24 * time.Hour)

	approvedPath := mkFile("approved.mp4")
	archivedPath := mkFile("archived.mp4")
	stalePath := mkFile("stale.mp4")

	_ = st.SaveJob(&model.RenderJob{
		ID: "job-u05-approved", Title: "Approved Old", Status: "done",
		ReviewStatus: "approved", OutputPath: approvedPath, OutputFile: "approved.mp4", CreatedAt: oldTime,
	})
	_ = st.SaveJob(&model.RenderJob{
		ID: "job-u05-archived", Title: "Archived Pending Old", Status: "done",
		ReviewStatus: "pending_review", OutputPath: archivedPath, OutputFile: "archived.mp4", CreatedAt: oldTime,
	})
	_ = st.SaveJob(&model.RenderJob{
		ID: "job-u05-stale", Title: "Unapproved Stale", Status: "done",
		ReviewStatus: "pending_review", OutputPath: stalePath, OutputFile: "stale.mp4", CreatedAt: oldTime,
	})

	// RBAC on POST /api/jobs/{id}/archive: agent & clipper -> 403, qc -> 200 (and reviewStatus untouched!)
	for _, tc := range []struct {
		hdr, val string
		want     int
	}{
		{"X-Agent-Key", srv.AgentKey, http.StatusForbidden},
		{"X-Access-Key", clipper.AccessKey, http.StatusForbidden},
		{"X-Access-Key", qc.AccessKey, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/jobs/job-u05-archived/archive", bytes.NewBufferString(`{"archived":true}`))
		req.Header.Set(tc.hdr, tc.val)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("archive with %s expected %d, got %d: %s", tc.hdr, tc.want, rec.Code, rec.Body.String())
		}
	}
	archJob, _ := st.GetJob("job-u05-archived")
	if !archJob.Archived || archJob.ReviewStatus != "pending_review" {
		t.Fatalf("archive must set archived=true without changing reviewStatus, got %+v", archJob)
	}

	// Run CleanupStorage(3) -> approved & archived survive; unapproved stale is purged WITH tombstone!
	st.CleanupStorage(3)
	if !pathExists(approvedPath) {
		t.Fatalf("approved clip (>3 days) MUST survive CleanupStorage(3)")
	}
	if !pathExists(archivedPath) {
		t.Fatalf("archived clip (>3 days) MUST survive CleanupStorage(3)")
	}
	if pathExists(stalePath) {
		t.Fatalf("unapproved stale clip (>3 days) should have been purged")
	}
	staleAfter, ok := st.GetJob("job-u05-stale")
	if !ok || staleAfter.PurgedAt == nil {
		t.Fatalf("purged job must keep metadata tombstone with PurgedAt for 410 Gone, got ok=%v job=%+v", ok, staleAfter)
	}

	// GET /api/jobs/job-u05-stale/download -> 410 Gone with purge date!
	reqGone := httptest.NewRequest(http.MethodGet, "/api/jobs/job-u05-stale/download", nil)
	reqGone.Header.Set("X-Agent-Key", srv.AgentKey)
	recGone := httptest.NewRecorder()
	h.ServeHTTP(recGone, reqGone)
	if recGone.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone after CleanupStorage purge, got %d: %s", recGone.Code, recGone.Body.String())
	}
}

func TestV13_U07_StoryboardErrorCellAndProjectFramesEndpoint(t *testing.T) {
	srv, st, h, _, _ := setupV13TestServer(t)
	vidPath := generateTestMP4(t, t.TempDir(), 20)

	proj := &model.Project{
		ID:             "proj-u07",
		Title:          "Frames Verification VOD",
		DurationSec:    20,
		LocalVideoPath: vidPath,
		Status:         "ready",
	}
	_ = st.SaveProject(proj)

	// 1. Storyboard with 2 valid timestamps + 1 out-of-range timestamp (999s) -> error cell + failedCount >= 1
	sbReq := httptest.NewRequest(http.MethodPost, "/api/projects/proj-u07/storyboard",
		bytes.NewBufferString(`{"timestamps":[2, 16, 999], "cols":3}`))
	sbReq.Header.Set("X-Agent-Key", srv.AgentKey)
	sbRec := httptest.NewRecorder()
	h.ServeHTTP(sbRec, sbReq)
	if sbRec.Code != http.StatusOK {
		t.Fatalf("storyboard failed: %d %s", sbRec.Code, sbRec.Body.String())
	}
	var sbOut struct {
		OK               bool `json:"ok"`
		FailedCount      int  `json:"failedCount"`
		UniqueFrameCount int  `json:"uniqueFrameCount"`
		Frames           []struct {
			OK         bool   `json:"ok"`
			IsOriginal bool   `json:"isOriginal"`
			MD5        string `json:"md5"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(sbRec.Body.Bytes(), &sbOut); err != nil {
		t.Fatalf("decode storyboard: %v", err)
	}
	if sbOut.UniqueFrameCount < 2 || sbOut.FailedCount < 1 {
		t.Fatalf("expected >=2 unique frames and >=1 failed cell, got %+v", sbOut)
	}

	// 2. GET /api/projects/{id}/frames?start=1&end=18&n=3 -> 3 distinct real frames (allDistinct=true, verified=true)
	frReq := httptest.NewRequest(http.MethodGet, "/api/projects/proj-u07/frames?start=1&end=18&n=3", nil)
	frReq.Header.Set("X-Agent-Key", srv.AgentKey)
	frRec := httptest.NewRecorder()
	h.ServeHTTP(frRec, frReq)
	if frRec.Code != http.StatusOK {
		t.Fatalf("GET /frames failed: %d %s", frRec.Code, frRec.Body.String())
	}
	var frOut struct {
		OK             bool `json:"ok"`
		OKCount        int  `json:"okCount"`
		UniqueMD5Count int  `json:"uniqueMd5Count"`
		AllDistinct    bool `json:"allDistinct"`
		Verified       bool `json:"verified"`
		Frames         []struct {
			OK         bool   `json:"ok"`
			IsOriginal bool   `json:"isOriginal"`
			IsPoster   bool   `json:"isPoster"`
			MD5        string `json:"md5"`
			ImageURL   string `json:"imageUrl"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(frRec.Body.Bytes(), &frOut); err != nil {
		t.Fatalf("decode /frames: %v", err)
	}
	if !frOut.OK || frOut.OKCount != 3 || frOut.UniqueMD5Count != 3 || !frOut.AllDistinct || !frOut.Verified {
		t.Fatalf("expected 3 distinct verified frames, got %+v", frOut)
	}
	// Verify first extracted frame URL is downloadable with Content-Length
	imgReq := httptest.NewRequest(http.MethodGet, frOut.Frames[0].ImageURL, nil)
	imgReq.Header.Set("X-Agent-Key", srv.AgentKey)
	imgRec := httptest.NewRecorder()
	h.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK || imgRec.Body.Len() <= 1024 || imgRec.Header().Get("Content-Length") == "" {
		t.Fatalf("expected downloadable frame JPEG with Content-Length, got code=%d len=%d cl=%q", imgRec.Code, imgRec.Body.Len(), imgRec.Header().Get("Content-Length"))
	}
}
