package renderer

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"klipforge/internal/analyzer"
	"klipforge/internal/audiofx"
	"klipforge/internal/deps"
	"klipforge/internal/events"
	"klipforge/internal/model"
	"klipforge/internal/notify"
	"klipforge/internal/store"
	"klipforge/internal/youtube"
)

// WorkerPool runs clip download + FFmpeg render jobs concurrently using goroutines.
type WorkerPool struct {
	Store   *store.Store
	Deps    *deps.Manager
	YT      *youtube.Client
	Audio   *audiofx.Library
	Broker  *events.Broker

	queue              chan string
	mu                 sync.Mutex
	cancels            map[string]context.CancelFunc
	jobSeq             atomic.Uint64
	whisperUnavailable atomic.Bool
}

func resolveAutoEncoder(requested string, encoders []string) string {
	req := strings.TrimSpace(requested)
	if req != "" && !strings.EqualFold(req, "auto") {
		return req
	}
	for _, preferred := range []string{"h264_nvenc", "h264_qsv", "h264_amf"} {
		for _, avail := range encoders {
			if strings.EqualFold(strings.TrimSpace(avail), preferred) {
				return preferred
			}
		}
	}
	return "libx264"
}

func NewWorkerPool(st *store.Store, d *deps.Manager, yt *youtube.Client, audioLib *audiofx.Library, broker *events.Broker) *WorkerPool {
	wp := &WorkerPool{
		Store:   st,
		Deps:    d,
		YT:      yt,
		Audio:   audioLib,
		Broker:  broker,
		queue:   make(chan string, 128),
		cancels: make(map[string]context.CancelFunc),
	}
	// Clean up stale temp folders left behind by interrupted/canceled jobs so disk space never fills up!
	if tmpRoot := filepath.Join(st.DataDir, "tmp"); tmpRoot != "" {
		if entries, err := os.ReadDir(tmpRoot); err == nil {
			for _, ent := range entries {
				_ = os.RemoveAll(filepath.Join(tmpRoot, ent.Name()))
			}
		}
	}
	workers := st.GetSettings().MaxWorkers
	if workers < 1 {
		workers = 2
	}
	for i := 0; i < workers; i++ {
		go wp.workerLoop(i + 1)
	}
	return wp
}

func (wp *WorkerPool) checkDiskGuard() error {
	ds := wp.Store.DiskStats()
	if ds.LowDisk {
		return fmt.Errorf("sisa disk tinggal %.2f GB (batas aman %.1f GB). Bersihkan folder outputs/klip lama dulu di Settings sebelum render", ds.FreeGB, ds.MinFreeGB)
	}
	return nil
}

// Enqueue creates and queues a new RenderJob.
func (wp *WorkerPool) Enqueue(opts model.RenderOptions) (*model.RenderJob, error) {
	return wp.EnqueueWithReview(opts, "", "")
}

// EnqueueWithReview creates a RenderJob optionally tagged for Human-in-the-Loop (HITL) Autopilot Review.
func (wp *WorkerPool) EnqueueWithReview(opts model.RenderOptions, reviewStatus, autopilotID string) (*model.RenderJob, error) {
	if err := wp.checkDiskGuard(); err != nil {
		return nil, err
	}
	proj, ok := wp.Store.GetProject(opts.ProjectID)
	if !ok {
		return nil, fmt.Errorf("project tidak ditemukan: %s", opts.ProjectID)
	}

	camp, _ := wp.Store.GetCampaign(opts.CampaignID)
	if camp == nil && proj.CampaignID != "" {
		camp, _ = wp.Store.GetCampaign(proj.CampaignID)
	}

	settings := wp.Store.GetSettings()
	if opts.Encoder == "" {
		opts.Encoder = settings.DefaultEncoder
	}
	if opts.Preset == "" {
		opts.Preset = settings.DefaultPreset
	}
	if opts.CRF <= 0 {
		opts.CRF = settings.DefaultCRF
	}
	if opts.EndSec <= opts.StartSec {
		return nil, fmt.Errorf("endSec harus lebih besar dari startSec")
	}
	if proj.DurationSec > 0 && opts.EndSec > proj.DurationSec+5 {
		return nil, fmt.Errorf("End (%.0fs) melebihi durasi total video (%.0fs) — cek lagi kemungkinan typo angka!", opts.EndSec, proj.DurationSec)
	}
	if opts.EndSec-opts.StartSec > 600 {
		return nil, fmt.Errorf("durasi klip terlalu panjang (%.0f detik / maks 10 menit per klip) — cek lagi angka Start/End!", opts.EndSec-opts.StartSec)
	}

	// Infer peak offset inside clip if candidate ID matches
	if opts.VideoFX.PeakOffsetSec <= 0 && opts.CandidateID != "" {
		for _, c := range proj.Candidates {
			if c.ID == opts.CandidateID {
				offset := c.PeakSec - opts.StartSec
				if offset > 0.3 && offset < (opts.EndSec-opts.StartSec)-0.5 {
					opts.VideoFX.PeakOffsetSec = offset
				}
				break
			}
		}
	}

	campName := "Custom"
	campID := ""
	var forbidden []string
	if camp != nil {
		campName = camp.Name
		campID = camp.ID
		forbidden = camp.ForbiddenWords
	}

	jobID := fmt.Sprintf("job-%d-%d", time.Now().UnixNano(), wp.jobSeq.Add(1))
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = fmt.Sprintf("Clip %s", formatRange(opts.StartSec, opts.EndSec))
	}
	if len(forbidden) > 0 {
		if analyzer.ContainsForbiddenWord(title, forbidden) {
			return nil, fmt.Errorf("title mengandung kata terlarang campaign: %q", title)
		}
		if strings.TrimSpace(opts.HookText) != "" && analyzer.ContainsForbiddenWord(opts.HookText, forbidden) {
			return nil, fmt.Errorf("hookText mengandung kata terlarang campaign: %q", opts.HookText)
		}
	}

	caption, hashtags := buildPostKit(title, opts.HookText, camp)
	compliance := evaluateCompliance(opts, camp)

	job := &model.RenderJob{
		ID:           jobID,
		ProjectID:    proj.ID,
		ProjectTitle: proj.Title,
		CampaignID:   campID,
		CampaignName: campName,
		Title:        title,
		Options:      opts,
		Status:       "queued",
		Stage:        "Menunggu antrean worker...",
		Progress:     0,
		PostCaption:  caption,
		HashtagLine:  hashtags,
		Compliance:   compliance,
		ReviewStatus: reviewStatus,
		AutopilotID:  autopilotID,
		CreatedByID:  opts.ActorID,
		CreatedBy:    opts.ActorName,
		CreatedVia:   opts.ActorVia,
		BoardColumn:  opts.InitialBoard,
		CreatedAt:    time.Now(),
	}

	if err := wp.Store.SaveJob(job); err != nil {
		return nil, err
	}
	wp.Broker.Publish("job_update", job)
	wp.queue <- job.ID
	return job, nil
}

// Cancel stops a queued or running job.
func (wp *WorkerPool) Cancel(jobID string) {
	wp.mu.Lock()
	cancel, ok := wp.cancels[jobID]
	wp.mu.Unlock()
	if ok {
		cancel()
	}
	if updated, exists := wp.Store.UpdateJob(jobID, func(j *model.RenderJob) {
		if j.Status == "queued" || j.Status == "downloading" || j.Status == "rendering" {
			j.Status = "canceled"
			j.Stage = "Dibatalkan pengguna"
		}
	}); exists && updated.Status == "canceled" {
		wp.Broker.Publish("job_update", updated)
	}
}

// EnqueueCompilation creates and queues a multi-clip Top-N Countdown or Rapid Compilation job!
func (wp *WorkerPool) EnqueueCompilation(opts model.CompileOptions) (*model.RenderJob, error) {
	if err := wp.checkDiskGuard(); err != nil {
		return nil, err
	}
	if len(opts.Segments) == 0 {
		return nil, fmt.Errorf("minimal 1 klip diperlukan untuk membuat Top-N / Kompilasi")
	}
	// Upfront validation of every segment so bad timestamps never fail halfway through downloading!
	total := len(opts.Segments)
	for i := range opts.Segments {
		seg := &opts.Segments[i]
		rankNum := total - i
		if seg.StartSec < 0 {
			seg.StartSec = 0
		}
		if seg.EndSec <= seg.StartSec+0.5 {
			return nil, fmt.Errorf("durasi klip #%d (%s) tidak valid: End (%.0fs) harus lebih besar dari Start (%.0fs)", rankNum, seg.Label, seg.EndSec, seg.StartSec)
		}
		proj, ok := wp.Store.GetProject(seg.ProjectID)
		if !ok {
			return nil, fmt.Errorf("project untuk klip #%d tidak ditemukan", rankNum)
		}
		if proj.DurationSec > 0 && seg.EndSec > proj.DurationSec+5 {
			return nil, fmt.Errorf("klip #%d (%s) kemungkinan TYPO: End (%.0fs) melebihi durasi video (%.0fs)! Silakan ubah lewat tombol 'Edit Menit VOD'", rankNum, seg.Label, seg.EndSec, proj.DurationSec)
		}
		if seg.EndSec-seg.StartSec > 180 {
			return nil, fmt.Errorf("klip #%d (%s) terlalu panjang (%.0f detik — maks 180 detik per slot Top-N). Cek lagi angka Start (%.0fs) & End (%.0fs)!", rankNum, seg.Label, seg.EndSec-seg.StartSec, seg.StartSec, seg.EndSec)
		}
	}
	camp, _ := wp.Store.GetCampaign(opts.CampaignID)
	var forbidden []string
	if camp != nil {
		forbidden = camp.ForbiddenWords
	}
	if len(forbidden) > 0 && strings.TrimSpace(opts.Title) != "" && analyzer.ContainsForbiddenWord(opts.Title, forbidden) {
		return nil, fmt.Errorf("title kompilasi mengandung kata terlarang campaign: %q", opts.Title)
	}
	for i, seg := range opts.Segments {
		if len(forbidden) > 0 && strings.TrimSpace(seg.Label) != "" && analyzer.ContainsForbiddenWord(seg.Label, forbidden) {
			return nil, fmt.Errorf("segmen #%d label mengandung kata terlarang campaign: %q", i+1, seg.Label)
		}
		if seg.TextOverlay != nil && strings.TrimSpace(seg.TextOverlay.Text) != "" {
			if analyzer.ContainsForbiddenWord(seg.TextOverlay.Text, forbidden) {
				return nil, fmt.Errorf("segmen #%d textOverlay mengandung kata terlarang campaign: %q", i+1, seg.TextOverlay.Text)
			}
		}
	}
	settings := wp.Store.GetSettings()
	if opts.Encoder == "" {
		opts.Encoder = settings.DefaultEncoder
	}
	if opts.Preset == "" {
		opts.Preset = settings.DefaultPreset
	}
	if opts.CRF <= 0 {
		opts.CRF = settings.DefaultCRF
	}
	if opts.Mode == "" {
		opts.Mode = "top_countdown"
	}
	if opts.BumperDuration <= 0 {
		opts.BumperDuration = 0.85
	}
	if opts.BumperSFXID == "" {
		opts.BumperSFXID = "sfx-boom"
	}

	campName := "Custom"
	campID := ""
	if camp != nil {
		campName = camp.Name
		campID = camp.ID
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = fmt.Sprintf("Top %d Viral Moments", len(opts.Segments))
	}

	jobID := fmt.Sprintf("comp-%d-%d", time.Now().UnixNano(), wp.jobSeq.Add(1))
	caption, hashtags := buildPostKit(title, title, camp)

	// Build compliance evaluation
	comp := model.ComplianceCheck{HasValueAdd: true}
	if camp != nil {
		if opts.UseWatermark && camp.Watermark.Enabled {
			if camp.Watermark.FilePath != "" && fileExists(camp.Watermark.FilePath) {
				comp.WatermarkApplied = true
			} else {
				comp.Warnings = append(comp.Warnings, "Watermark campaign belum di-upload!")
			}
		}
		if opts.UseOutro && camp.Outro.Enabled {
			if camp.Outro.FilePath != "" && fileExists(camp.Outro.FilePath) {
				comp.OutroApplied = true
				comp.OutroClean = !camp.Watermark.OnOutro
			} else {
				comp.Warnings = append(comp.Warnings, "Video Outro 3 detik belum di-upload!")
			}
		}
		comp.HashtagsReady = len(camp.Hashtags) > 0
	}

	optsCopy := opts
	var initialAutoEdit *model.AutoEditDecision
	if opts.InitialPlan != nil && opts.InitialPlan.AutoEdit != nil {
		aeCopy := *opts.InitialPlan.AutoEdit
		initialAutoEdit = &aeCopy
	}
	job := &model.RenderJob{
		ID:           jobID,
		JobType:      "compilation",
		ProjectID:    opts.Segments[0].ProjectID,
		ProjectTitle: fmt.Sprintf("Kompilasi %d Klip", len(opts.Segments)),
		CampaignID:   campID,
		CampaignName: campName,
		Title:        title,
		CompileOpts:  &optsCopy,
		AppliedPlan:  opts.InitialPlan,
		AutoEdit:     initialAutoEdit,
		Status:       "queued",
		Stage:        fmt.Sprintf("Antrean Top-%d Kompilasi (%d klip)...", len(opts.Segments), len(opts.Segments)),
		Progress:     0,
		PostCaption:  caption,
		HashtagLine:  hashtags,
		Compliance:   comp,
		CreatedByID:  opts.ActorID,
		CreatedBy:    opts.ActorName,
		CreatedVia:   opts.ActorVia,
		BoardColumn:  opts.InitialBoard,
		CreatedAt:    time.Now(),
	}

	if err := wp.Store.SaveJob(job); err != nil {
		return nil, err
	}
	wp.Broker.Publish("job_update", job)
	wp.queue <- job.ID
	return job, nil
}

// EnqueuePostEdit creates a fast local post-edit job (Trim start/end + stamp additional SFX/BGM)
// from an already-rendered clip WITHOUT re-downloading anything from YouTube!
func (wp *WorkerPool) EnqueuePostEdit(opts model.PostEditOptions) (*model.RenderJob, error) {
	if err := wp.checkDiskGuard(); err != nil {
		return nil, err
	}
	srcJob, ok := wp.Store.GetJob(opts.SourceJobID)
	if !ok {
		return nil, fmt.Errorf("klip sumber tidak ditemukan")
	}
	if srcJob.Status != "done" || srcJob.OutputPath == "" || !fileExists(srcJob.OutputPath) {
		return nil, fmt.Errorf("file video hasil klip sumber belum tersedia")
	}
	if opts.TrimStartSec < 0 {
		opts.TrimStartSec = 0
	}
	if opts.TrimEndSec > 0 && opts.TrimEndSec <= opts.TrimStartSec+0.5 {
		return nil, fmt.Errorf("durasi potong tidak valid: End (%.1fs) harus lebih besar dari Start (%.1fs)", opts.TrimEndSec, opts.TrimStartSec)
	}
	if opts.Speed < 0.50 || opts.Speed > 2.00 {
		opts.Speed = 1.0
	}

	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = srcJob.Title + " (Edit)"
	}

	jobID := fmt.Sprintf("edit-%d-%d", time.Now().UnixNano(), wp.jobSeq.Add(1))
	optsCopy := opts
	comp := srcJob.Compliance
	comp.HasValueAdd = true
	if opts.Watermark != nil && opts.Watermark.Enabled {
		wmPath := strings.TrimSpace(opts.Watermark.FilePath)
		if wmPath == "" && srcJob.CampaignID != "" {
			if camp, ok := wp.Store.GetCampaign(srcJob.CampaignID); ok && camp != nil {
				wmPath = camp.Watermark.FilePath
			}
		} else if wmPath != "" {
			wmPath = filepath.Join(wp.Store.AssetsDir, filepath.Base(wmPath))
		}
		if wmPath != "" && fileExists(wmPath) {
			comp.WatermarkApplied = true
			comp.Warnings = filterOutWatermarkWarnings(comp.Warnings)
		}
	}

	job := &model.RenderJob{
		ID:           jobID,
		JobType:      "post_edit",
		ProjectID:    srcJob.ProjectID,
		ProjectTitle: srcJob.ProjectTitle,
		CampaignID:   srcJob.CampaignID,
		CampaignName: srcJob.CampaignName,
		Title:        title,
		Options:      srcJob.Options,
		CompileOpts:  srcJob.CompileOpts,
		PostEditOpts: &optsCopy,
		Status:       "queued",
		Stage:        "Antrean Edit Manual (Trim / +SFX)...",
		Progress:     0,
		PostCaption:  srcJob.PostCaption,
		HashtagLine:  srcJob.HashtagLine,
		Compliance:   comp,
		CreatedByID:  opts.ActorID,
		CreatedBy:    opts.ActorName,
		CreatedVia:   opts.ActorVia,
		BoardColumn:  opts.InitialBoard,
		CreatedAt:    time.Now(),
	}

	if err := wp.Store.SaveJob(job); err != nil {
		return nil, err
	}
	wp.Broker.Publish("job_update", job)
	wp.queue <- job.ID
	return job, nil
}

func (wp *WorkerPool) workerLoop(workerID int) {
	for jobID := range wp.queue {
		wp.processJob(workerID, jobID)
	}
}

func (wp *WorkerPool) processJob(workerID int, jobID string) {
	job, ok := wp.Store.GetJob(jobID)
	if !ok || job.Status == "canceled" {
		return
	}
	if job.JobType == "compilation" && job.CompileOpts != nil {
		wp.processCompilationJob(workerID, job)
		return
	}
	if job.JobType == "post_edit" && job.PostEditOpts != nil {
		wp.processPostEditJob(workerID, job)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	wp.mu.Lock()
	wp.cancels[jobID] = cancel
	wp.mu.Unlock()
	defer func() {
		cancel()
		wp.mu.Lock()
		delete(wp.cancels, jobID)
		wp.mu.Unlock()
	}()

	proj, ok := wp.Store.GetProject(job.ProjectID)
	if !ok {
		wp.failJob(job, "Project tidak ditemukan")
		return
	}
	var camp *model.Campaign
	if job.CampaignID != "" {
		camp, _ = wp.Store.GetCampaign(job.CampaignID)
	}

	settings := wp.Store.GetSettings()
	workDir := filepath.Join(wp.Store.DataDir, "tmp", job.ID)
	_ = os.MkdirAll(workDir, 0o755)
	defer os.RemoveAll(workDir)

	opts := job.Options
	clipDur := opts.EndSec - opts.StartSec
	speed := opts.VideoFX.Speed
	if speed < 0.50 || speed > 2.00 {
		speed = 1.0
	}
	sourcePath := ""
	seekStart := 0.0

	// Step 1: Use local full video if available, otherwise fast-download just this clip section
	if proj.LocalVideoPath != "" && fileExists(proj.LocalVideoPath) {
		sourcePath = proj.LocalVideoPath
		seekStart = opts.StartSec
		wp.updateJob(job, "rendering", "Memotong langsung dari video lokal...", 12, "")
	} else {
		wp.updateJob(job, "downloading", fmt.Sprintf("Download segmen %s via yt-dlp...", formatRange(opts.StartSec, opts.EndSec)), 5, "")
		wp.Broker.Log("worker", "info", fmt.Sprintf("[W%d] Download segmen %s (%s)", workerID, job.Title, formatRange(opts.StartSec, opts.EndSec)))

		secFile := filepath.Join(workDir, "segment.mp4")
		err := wp.YT.DownloadSection(ctx, proj.SourceURL, opts.StartSec, opts.EndSec, secFile, settings, func(pct float64, line string) {
			if pct >= 0 {
				wp.updateJob(job, "downloading", fmt.Sprintf("Downloading segmen (%.0f%%)...", pct), 5+pct*0.30, "")
			}
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			wp.failJob(job, err.Error())
			return
		}
		sourcePath = secFile
		seekStart = 0
	}

	depSt := wp.Deps.GetStatus()

	// Step 1b (B3.2 & B3.3): Optional Scene-Cut Snapping + Silence Trim (NEVER trims inside peakSec window!)
	relPeak := opts.VideoFX.PeakOffsetSec
	if relPeak <= 0.5 || relPeak >= clipDur-0.5 {
		relPeak = clipDur * 0.45
	}
	var detectedCuts []float64
	if opts.SceneSnap && sourcePath != "" {
		var cuts []float64
		engine := ""
		if seekStart > 0 {
			if cached := wp.loadProjectScenes(proj); len(cached) > 0 {
				cuts = cached
				engine = "cached_scenes"
			} else if scRes, err := analyzer.DetectSceneCutsWindow(ctx, settings.SceneDetectBin, depSt.FFmpegPath, sourcePath, seekStart, clipDur); err == nil && len(scRes.Cuts) > 0 {
				cuts = scRes.Cuts
				engine = scRes.Engine
			}
		} else if scRes, err := analyzer.DetectSceneCuts(ctx, settings.SceneDetectBin, depSt.FFmpegPath, sourcePath); err == nil && len(scRes.Cuts) > 0 {
			cuts = scRes.Cuts
			engine = scRes.Engine
		}
		if len(cuts) > 0 {
			detectedCuts = cuts
			ns, ne, snapped := analyzer.SnapBoundariesToScenes(seekStart, seekStart+clipDur, seekStart+relPeak, cuts, 3.0, 8.0)
			if snapped {
				deltaStart := ns - seekStart
				seekStart = ns
				clipDur = ne - ns
				opts.StartSec += deltaStart
				opts.EndSec = opts.StartSec + clipDur
				relPeak -= deltaStart
				if relPeak <= 0.3 || relPeak >= clipDur-0.3 {
					relPeak = clipDur * 0.45
				}
				opts.VideoFX.PeakOffsetSec = relPeak
				wp.Broker.Log("worker", "info", fmt.Sprintf("[W%d] Scene-Snap (%s): batas klip diselaraskan ke cut nyata [%.1f-%.1fs]", workerID, engine, seekStart, seekStart+clipDur))
			}
		}
	}
	if opts.SilenceTrim && sourcePath != "" {
		var segEnergy []float64
		if seekStart == 0 {
			if e, err := analyzer.AnalyzeAudioEnergy(ctx, depSt.FFmpegPath, sourcePath, clipDur); err == nil {
				segEnergy = e
			}
		} else {
			if raw, err := os.ReadFile(filepath.Join(wp.Store.ProjectDir(proj.ID), "audio_energy.json")); err == nil {
				_ = json.Unmarshal(raw, &segEnergy)
			}
		}
		if len(segEnergy) > 0 {
			ns, ne, trimmed, reason := analyzer.TrimSilenceFromEnergy(segEnergy, seekStart, seekStart+clipDur, seekStart+relPeak, analyzer.DefaultSilenceTrimConfig())
			if trimmed {
				deltaStart := ns - seekStart
				seekStart = ns
				clipDur = ne - ns
				opts.StartSec += deltaStart
				opts.EndSec = opts.StartSec + clipDur
				relPeak -= deltaStart
				if relPeak <= 0.3 || relPeak >= clipDur-0.3 {
					relPeak = clipDur * 0.45
				}
				opts.VideoFX.PeakOffsetSec = relPeak
				wp.Broker.Log("worker", "info", fmt.Sprintf("[W%d] Silence-Trim: %s", workerID, reason))
			}
		}
	}

	// Step 1c: Resolve auto layout (facecam_auto -> facecam_top_neon / face_track) BEFORE generating ASS so subtitle positioning matches!
	hadCachedBox := proj.FacecamBox != nil
	ResolveAutoLayout(ctx, &opts.Layout, proj, sourcePath, clipDur)
	if !hadCachedBox && proj.FacecamBox != nil {
		_ = wp.Store.SaveProject(proj)
	}

	// Step 2: Generate ASS Viral Word-by-Word Karaoke Subtitles + Animated Hook Banner (zero tofu boxes!)
	subASS := ""
	var cues []model.TranscriptCue
	if opts.Subtitles.Enabled {
		// Prefer speaker-diarized cues (B3.4) if available for speaker-colored karaoke!
		diarPath := filepath.Join(wp.Store.ProjectDir(proj.ID), "diarized_cues.json")
		if raw, err := os.ReadFile(diarPath); err == nil {
			_ = json.Unmarshal(raw, &cues)
		}
		if len(cues) == 0 && proj.SubtitlePath != "" && fileExists(proj.SubtitlePath) {
			if parsed, err := youtube.ParseSubtitleFile(proj.SubtitlePath); err == nil && len(parsed) > 0 {
				cues = parsed
			}
		}
		// Optional local Whisper sidecar word-timing upgrade (cached negative when absent!)
		cues = wp.maybeTranscribeWordTimings(ctx, depSt.FFmpegPath, sourcePath, workDir, seekStart, clipDur, opts.StartSec, opts.EndSec, cues)
	}
	if len(cues) > 0 || strings.TrimSpace(opts.HookText) != "" {
		wp.updateJob(job, "rendering", "Menyiapkan Karaoke Subtitles & Animated Hook (.ASS)...", 36, "")
		outW, outH := ResolveOutputDimensions(opts.Layout, 1920, 1080)
		assPath := filepath.Join(workDir, "captions.ass")
		if count, err := GenerateASS(cues, opts.StartSec, opts.EndSec, speed, outW, outH, opts.Subtitles, opts.HookText, opts.Layout.CropMode, assPath); err == nil && count > 0 {
			subASS = assPath
		}
	}

	// Step 3: Resolve Backsound (BGM) + Sound Effects (SFX) cues from Audio Library
	// Support SFXAutoPreset == "auto_by_moment" (explicit BGMAssetID / SFXCues ALWAYS win!)
	peakOffset := opts.VideoFX.PeakOffsetSec
	if peakOffset <= 0.2 || peakOffset >= clipDur-0.5 {
		peakOffset = clipDur * 0.38
	}
	momentType := wp.inferCandidateMomentType(proj, opts)
	bgmAssetID := strings.TrimSpace(opts.AudioFX.BGMAssetID)
	var autoSFX []model.SFXCue
	if wp.Audio != nil && opts.AudioFX.SFXAutoPreset == "auto_by_moment" {
		explicitSFX := ""
		if len(opts.AudioFX.SFXCues) > 0 {
			explicitSFX = opts.AudioFX.SFXCues[0].AssetID
		}
		dec := wp.Audio.ResolveAutoEditForMoment(momentType, explicitSFX, bgmAssetID)
		if bgmAssetID == "" && dec.BGMID != "" {
			bgmAssetID = dec.BGMID
		}
		if len(opts.AudioFX.SFXCues) == 0 && dec.SFXID != "" {
			rules := wp.Audio.GetMomentEditMap()
			rule := rules[dec.MomentType]
			if rule.SecondarySFXID != "" && dec.SFXID == rule.SFXID {
				autoSFX = []model.SFXCue{
					{AssetID: dec.SFXID, AtSec: math.Max(0.1, peakOffset-1.6), Volume: 0.78},
					{AssetID: rule.SecondarySFXID, AtPeak: true, Volume: 1.02},
				}
			} else {
				autoSFX = []model.SFXCue{
					{AssetID: dec.SFXID, AtPeak: true, Volume: 0.96},
				}
			}
		}
		decCopy := dec
		job.AutoEdit = &decCopy
		wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
			c := decCopy
			j.AutoEdit = &c
		})
	}

	bgmPath := ""
	if wp.Audio != nil && bgmAssetID != "" {
		if a, ok := wp.Audio.Get(bgmAssetID); ok && fileExists(a.FilePath) {
			bgmPath = a.FilePath
		}
	}
	audioFXForResolve := opts.AudioFX
	if len(autoSFX) > 0 {
		audioFXForResolve.SFXAutoPreset = "custom"
		audioFXForResolve.SFXCues = autoSFX
	}
	resolvedSFX := wp.resolveSFXCues(audioFXForResolve, peakOffset, clipDur)

	// Step 4: Prepare campaign watermark / intro / outro paths
	var wmCfg *model.WatermarkConfig
	var introCfg *model.ClipAssetVideo
	var outroCfg *model.ClipAssetVideo
	if camp != nil {
		if opts.UseWatermark && camp.Watermark.Enabled && camp.Watermark.FilePath != "" && fileExists(camp.Watermark.FilePath) {
			cp := camp.Watermark
			wmCfg = &cp
		}
		if opts.UseIntro && camp.Intro.Enabled && camp.Intro.FilePath != "" && fileExists(camp.Intro.FilePath) {
			cp := camp.Intro
			introCfg = &cp
		}
		if opts.UseOutro && camp.Outro.Enabled && camp.Outro.FilePath != "" && fileExists(camp.Outro.FilePath) {
			cp := camp.Outro
			outroCfg = &cp
		}
	}

	// Step 5: Output path organized cleanly by campaign folder
	campSlug := sanitizeFilename(job.CampaignName)
	if campSlug == "" {
		campSlug = "clips"
	}
	outDir := filepath.Join(settings.OutputDir, campSlug)
	_ = os.MkdirAll(outDir, 0o755)
	fileName := fmt.Sprintf("%s_%s_%s.mp4",
		sanitizeFilename(job.Title),
		strings.ReplaceAll(formatRange(opts.StartSec, opts.EndSec), ":", ""),
		job.ID[len(job.ID)-5:],
	)
	outPath := filepath.Join(outDir, fileName)

	nowStart := time.Now()
	if updated, ok := wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
		j.Status = "rendering"
		j.Stage = "Rendering FFmpeg (FX + BGM/SFX + Watermark + Outro)..."
		j.Progress = 40
		j.WorkerID = workerID
		if j.StartedAt == nil {
			t := nowStart
			j.StartedAt = &t
		}
		j.BoardColumn = "render"
	}); ok {
		job = updated
		wp.Broker.Publish("job_update", updated)
	}

	peekCtx, stopPeek := context.WithCancel(ctx)
	go wp.runPeekLoop(peekCtx, job.ID, sourcePath, seekStart, clipDur)
	defer stopPeek()

	wp.Broker.Log("worker", "info", fmt.Sprintf("[W%d] Rendering %s (BGM:%v, SFX:%d, Color:%s, Motion:%s)",
		workerID, fileName, bgmPath != "", len(resolvedSFX), opts.VideoFX.ColorPreset, opts.VideoFX.MotionPreset))

	encoder := resolveAutoEncoder(opts.Encoder, depSt.Encoders)
	info, err := RenderClip(ctx, RenderInput{
		FFmpegPath:   depSt.FFmpegPath,
		FFprobePath:  depSt.FFprobePath,
		SourcePath:   sourcePath,
		SeekStart:    seekStart,
		ClipDuration: clipDur,
		OutputPath:   outPath,
		WorkDir:      workDir,
		Layout:       opts.Layout,
		Subtitles:    opts.Subtitles,
		SubtitleFile: subASS,
		HookText:     opts.HookText,
		AudioNorm:    opts.AudioNorm,
		VocalEnhance: opts.AudioFX.VocalEnhance,
		VideoFX:      opts.VideoFX,
		BGMPath:      bgmPath,
		BGMVolume:    opts.AudioFX.BGMVolume,
		BGMAutoDuck:  opts.AudioFX.AutoDuck,
		SFXCues:      resolvedSFX,
		Watermark:    wmCfg,
		Intro:        introCfg,
		Outro:        outroCfg,
		Encoder:      encoder,
		Preset:       opts.Preset,
		CRF:          opts.CRF,
		OnProgress: func(pct float64, speed string) {
			overall := 40.0 + pct*0.59
			if overall > 99 {
				overall = 99
			}
			wp.updateJob(job, "rendering", fmt.Sprintf("Rendering FFmpeg (%.0f%%) %s", pct, speed), overall, speed)
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		wp.failJob(job, err.Error())
		return
	}
	stopPeek()

	var size int64
	if fi, err := os.Stat(outPath); err == nil {
		size = fi.Size()
	}
	peekPath, peekURL, hasPeek := wp.GrabPeekFrameOnce(ctx, job.ID, outPath, math.Max(0.5, info.Duration*0.35))
	// B3.2 Cover Picker: sharpest face-present frame near peakSec inside the same shot (mapped to clip-relative time!)
	var coverPath, coverURL string
	coverDir := filepath.Join(wp.Store.DataDir, "covers")
	_ = os.MkdirAll(coverDir, 0o755)
	candCover := filepath.Join(coverDir, sanitizeFilename(job.ID)+".jpg")
	var relCuts []float64
	for _, c := range detectedCuts {
		rc := (c - seekStart) / speed
		if rc > 0.2 && rc < info.Duration-0.2 {
			relCuts = append(relCuts, rc)
		}
	}
	effPeak := math.Min(math.Max(0.5, info.Duration-0.5), relPeak/speed)
	shotS, shotE := analyzer.ShotBoundsAround(effPeak, info.Duration, relCuts)
	if covRes, err := PickSharpestCoverFrame(ctx, depSt.FFmpegPath, outPath, shotS, shotE, effPeak, candCover); err == nil && covRes.OK {
		coverPath = candCover
		coverURL = fmt.Sprintf("/api/jobs/%s/cover", job.ID)
	}

	now := time.Now()
	compliance := evaluateCompliance(opts, camp)
	if updated, ok := wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
		j.Status = "done"
		j.Stage = "Selesai & siap upload!"
		j.Progress = 100
		j.OutputPath = outPath
		j.OutputFile = fileName
		j.FileSizeBytes = size
		j.FinalDuration = info.Duration
		t := now
		j.CompletedAt = &t
		if j.ReviewStatus == "" {
			j.ReviewStatus = "pending_review"
		}
		if j.BoardColumn == "" || j.BoardColumn == "render" || j.BoardColumn == "kandidat" {
			j.BoardColumn = "review"
		}
		if hasPeek {
			j.PeekFramePath = peekPath
			j.PeekFrameURL = peekURL
		}
		if coverPath != "" {
			j.CoverFramePath = coverPath
			j.CoverFrameURL = coverURL
		}
		j.Compliance = compliance
	}); ok {
		job = updated
		wp.Broker.Publish("job_update", updated)
	}
	wp.Broker.Log("worker", "success", fmt.Sprintf("Clip selesai: %s (%.1fs, %.2f MB)", fileName, info.Duration, float64(size)/(1024*1024)))
	wp.notifyJobDone(job)
}

func (wp *WorkerPool) processCompilationJob(workerID int, job *model.RenderJob) {
	ctx, cancel := context.WithCancel(context.Background())
	wp.mu.Lock()
	wp.cancels[job.ID] = cancel
	wp.mu.Unlock()
	defer func() {
		cancel()
		wp.mu.Lock()
		delete(wp.cancels, job.ID)
		wp.mu.Unlock()
	}()

	opts := *job.CompileOpts
	var camp *model.Campaign
	if job.CampaignID != "" {
		camp, _ = wp.Store.GetCampaign(job.CampaignID)
	}
	settings := wp.Store.GetSettings()
	workDir := filepath.Join(wp.Store.DataDir, "tmp", job.ID)
	_ = os.MkdirAll(workDir, 0o755)
	defer os.RemoveAll(workDir)

	total := len(opts.Segments)
	resolved := make([]ResolvedCompileSegment, 0, total)
	allRankLabels := make(map[int]string)

	// Cache resolved stream URLs & subtitles per project so a 5-clip Top-N only calls yt-dlp ONCE (prevents YouTube 403!)
	streamCache := make(map[string]*youtube.StreamPair)
	cuesCache := make(map[string][]model.TranscriptCue)
	depSt := wp.Deps.GetStatus()

	// Step 1: Download or map each segment (countdown rank = total - i, e.g. 5, 4, 3, 2, 1!)
	for i, seg := range opts.Segments {
		if ctx.Err() != nil {
			return
		}
		rankNum := total - i
		lbl := strings.TrimSpace(seg.Label)
		if lbl == "" {
			lbl = fmt.Sprintf("Momen #%d", rankNum)
		}
		allRankLabels[rankNum] = lbl

		proj, ok := wp.Store.GetProject(seg.ProjectID)
		if !ok {
			wp.failJob(job, fmt.Sprintf("Project segmen #%d tidak ditemukan", rankNum))
			return
		}
		if seg.EndSec <= seg.StartSec {
			wp.failJob(job, fmt.Sprintf("Durasi segmen #%d (%s) tidak valid: End (%.0fs) harus > Start (%.0fs)", rankNum, lbl, seg.EndSec, seg.StartSec))
			return
		}

		// Load project subtitles once if available (prefer speaker-diarized cues B3.4!)
		var segCues []model.TranscriptCue
		if cachedCues, exists := cuesCache[proj.ID]; exists {
			segCues = cachedCues
		} else {
			diarPath := filepath.Join(wp.Store.ProjectDir(proj.ID), "diarized_cues.json")
			if raw, err := os.ReadFile(diarPath); err == nil {
				_ = json.Unmarshal(raw, &segCues)
			}
			if len(segCues) == 0 && proj.SubtitlePath != "" && fileExists(proj.SubtitlePath) {
				if parsed, err := youtube.ParseSubtitleFile(proj.SubtitlePath); err == nil {
					segCues = parsed
				}
			}
			cuesCache[proj.ID] = segCues
		}

		srcPath := ""
		seekStart := 0.0
		if proj.LocalVideoPath != "" && fileExists(proj.LocalVideoPath) {
			srcPath = proj.LocalVideoPath
			seekStart = seg.StartSec
		} else {
			dlPct := 5.0 + (float64(i)/float64(total))*30.0
			wp.updateJob(job, "downloading", fmt.Sprintf("Download segmen %d/%d (#%d %s)...", i+1, total, rankNum, lbl), dlPct, "")
			secFile := filepath.Join(workDir, fmt.Sprintf("dl_%d.mp4", i))

			// Resolve stream pair once per project URL -> slice directly via FFmpeg (zero YouTube API spam!)
			pair, hasCached := streamCache[proj.ID]
			if !hasCached {
				wp.updateJob(job, "downloading", fmt.Sprintf("Menyiapkan stream anti-403 (%d klip)...", total), 4, "")
				if resolvedPair, err := wp.YT.ResolveStreamPair(ctx, proj.SourceURL, settings); err == nil {
					pair = resolvedPair
					streamCache[proj.ID] = pair
				} else {
					streamCache[proj.ID] = nil
				}
			}

			var dlErr error
			if pair != nil {
				dlErr = wp.YT.CutSectionFromStreams(ctx, pair, seg.StartSec, seg.EndSec, secFile)
			} else {
				dlErr = fmt.Errorf("stream cache tidak tersedia")
			}

			// Automatic fallback to 3-tier resilient yt-dlp DownloadSection (H.264 -> HLS m3u8 -> 720p IPv4)
			if dlErr != nil {
				if ctx.Err() != nil {
					return
				}
				wp.Broker.Log("worker", "info", fmt.Sprintf("[W%d] Direct slice segmen #%d fallback ke 3-tier yt-dlp...", workerID, rankNum))
				wp.updateJob(job, "downloading", fmt.Sprintf("Download ulang segmen %d/%d (#%d %s)...", i+1, total, rankNum, lbl), dlPct, "")
				if err := wp.YT.DownloadSection(ctx, proj.SourceURL, seg.StartSec, seg.EndSec, secFile, settings, nil); err != nil {
					if ctx.Err() != nil {
						return
					}
					wp.failJob(job, fmt.Sprintf("Gagal download segmen #%d: %v", rankNum, err))
					return
				}
			}
			srcPath = secFile
			seekStart = 0
		}

		segStart := seg.StartSec
		segEnd := seg.EndSec
		segDur := segEnd - segStart
		segPeakRel := segDur * 0.45

		// Optional Scene-Snap + Silence-Trim per compilation segment (same offline engine as single clips!)
		if opts.SceneSnap && srcPath != "" {
			var cuts []float64
			if seekStart > 0 {
				if cached := wp.loadProjectScenes(proj); len(cached) > 0 {
					cuts = cached
				} else if scRes, err := analyzer.DetectSceneCutsWindow(ctx, settings.SceneDetectBin, depSt.FFmpegPath, srcPath, seekStart, segDur); err == nil {
					cuts = scRes.Cuts
				}
			} else if scRes, err := analyzer.DetectSceneCuts(ctx, settings.SceneDetectBin, depSt.FFmpegPath, srcPath); err == nil {
				cuts = scRes.Cuts
			}
			if len(cuts) > 0 {
				ns, ne, snapped := analyzer.SnapBoundariesToScenes(seekStart, seekStart+segDur, seekStart+segPeakRel, cuts, 3.0, 5.0)
				if snapped {
					deltaStart := ns - seekStart
					seekStart = ns
					segDur = ne - ns
					segStart += deltaStart
					segEnd = segStart + segDur
					segPeakRel = math.Max(0.5, segPeakRel-deltaStart)
				}
			}
		}
		if opts.SilenceTrim && srcPath != "" {
			var segEnergy []float64
			if seekStart == 0 {
				if e, err := analyzer.AnalyzeAudioEnergy(ctx, depSt.FFmpegPath, srcPath, segDur); err == nil {
					segEnergy = e
				}
			} else if raw, err := os.ReadFile(filepath.Join(wp.Store.ProjectDir(proj.ID), "audio_energy.json")); err == nil {
				_ = json.Unmarshal(raw, &segEnergy)
			}
			if len(segEnergy) > 0 {
				ns, ne, trimmed, _ := analyzer.TrimSilenceFromEnergy(segEnergy, seekStart, seekStart+segDur, seekStart+segPeakRel, analyzer.DefaultSilenceTrimConfig())
				if trimmed {
					deltaStart := ns - seekStart
					seekStart = ns
					segDur = ne - ns
					segStart += deltaStart
					segEnd = segStart + segDur
				}
			}
		}

		// Optional local Whisper sidecar word-timing upgrade per segment
		if opts.Subtitles.Enabled {
			segCues = wp.maybeTranscribeWordTimings(ctx, depSt.FFmpegPath, srcPath, workDir, seekStart, segDur, segStart, segEnd, segCues)
		}

		// Per-segment layout + facecam_auto resolution (respects seg.CropMode and each segment's project FacecamBox!)
		segLayout := opts.Layout
		if strings.TrimSpace(seg.CropMode) != "" {
			segLayout.CropMode = strings.TrimSpace(seg.CropMode)
		}
		hadBox := proj.FacecamBox != nil
		ResolveAutoLayout(ctx, &segLayout, proj, srcPath, segDur)
		if !hadBox && proj.FacecamBox != nil {
			_ = wp.Store.SaveProject(proj)
		}

		segEndSFXID := strings.TrimSpace(seg.EndSFXID)
		segBGMAssetID := strings.TrimSpace(seg.BGMAssetID)
		if wp.Audio != nil && opts.AudioFX.SFXAutoPreset == "auto_by_moment" && strings.TrimSpace(seg.MomentType) != "" {
			explicitBGM := segBGMAssetID
			if explicitBGM == "" {
				explicitBGM = strings.TrimSpace(opts.AudioFX.BGMAssetID)
			}
			dec := wp.Audio.ResolveAutoEditForMoment(seg.MomentType, segEndSFXID, explicitBGM)
			if segEndSFXID == "" && dec.SFXID != "" {
				segEndSFXID = dec.SFXID
			}
			if explicitBGM == "" && dec.BGMID != "" {
				segBGMAssetID = dec.BGMID
			}
			if job.AutoEdit == nil {
				decCopy := dec
				job.AutoEdit = &decCopy
				wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
					if j.AutoEdit == nil {
						c := decCopy
						j.AutoEdit = &c
					}
				})
			}
		}

		endSfxPath := ""
		if wp.Audio != nil && segEndSFXID != "" {
			if a, ok := wp.Audio.Get(segEndSFXID); ok && fileExists(a.FilePath) {
				endSfxPath = a.FilePath
			}
		}
		segBGMPath := ""
		if wp.Audio != nil && segBGMAssetID != "" {
			if a, ok := wp.Audio.Get(segBGMAssetID); ok && fileExists(a.FilePath) {
				segBGMPath = a.FilePath
			}
		}

		resolved = append(resolved, ResolvedCompileSegment{
			SourcePath:   srcPath,
			SeekStart:    seekStart,
			ClipDuration: segDur,
			RankNumber:   rankNum,
			Label:        lbl,
			Cues:         segCues,
			OrigStart:    segStart,
			OrigEnd:      segEnd,
			EndSFXPath:   endSfxPath,
			EndSFXOffset: seg.EndSFXOffset,
			Speed:        seg.Speed,
			SpeedRamp:    seg.SpeedRamp,
			Zoom:         seg.Zoom,
			TextOverlay:  seg.TextOverlay,
			Filter:       seg.Filter,
			Transition:   seg.Transition,
			BGMPath:      segBGMPath,
			Layout:       segLayout,
		})
	}

	globalBGMPath := ""
	if wp.Audio != nil && opts.AudioFX.BGMAssetID != "" {
		if a, ok := wp.Audio.Get(opts.AudioFX.BGMAssetID); ok && fileExists(a.FilePath) {
			globalBGMPath = a.FilePath
		}
	}

	bumperSfxPath := ""
	if wp.Audio != nil && opts.BumperSFXID != "" {
		if a, ok := wp.Audio.Get(opts.BumperSFXID); ok && fileExists(a.FilePath) {
			bumperSfxPath = a.FilePath
		}
	}

	var wmCfg *model.WatermarkConfig
	var outroCfg *model.ClipAssetVideo
	if camp != nil {
		if opts.UseWatermark && camp.Watermark.Enabled && camp.Watermark.FilePath != "" && fileExists(camp.Watermark.FilePath) {
			cp := camp.Watermark
			wmCfg = &cp
		}
		if opts.UseOutro && camp.Outro.Enabled && camp.Outro.FilePath != "" && fileExists(camp.Outro.FilePath) {
			cp := camp.Outro
			outroCfg = &cp
		}
	}

	campSlug := sanitizeFilename(job.CampaignName)
	if campSlug == "" {
		campSlug = "clips"
	}
	outDir := filepath.Join(settings.OutputDir, campSlug)
	_ = os.MkdirAll(outDir, 0o755)
	filePrefix := fmt.Sprintf("TOP%d", total)
	if opts.Mode == "edit_script" {
		filePrefix = "EDIT"
	}
	fileName := fmt.Sprintf("%s_%s_%s.mp4", filePrefix, sanitizeFilename(job.Title), job.ID[len(job.ID)-5:])
	outPath := filepath.Join(outDir, fileName)

	nowStart := time.Now()
	if updated, ok := wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
		j.WorkerID = workerID
		if j.StartedAt == nil {
			t := nowStart
			j.StartedAt = &t
		}
		j.BoardColumn = "render"
	}); ok {
		job = updated
		wp.Broker.Publish("job_update", updated)
	}
	var stopPeek context.CancelFunc = func() {}
	if len(resolved) > 0 {
		var peekCtx context.Context
		peekCtx, stopPeek = context.WithCancel(ctx)
		go wp.runPeekLoop(peekCtx, job.ID, resolved[0].SourcePath, resolved[0].SeekStart, resolved[0].ClipDuration)
		defer stopPeek()
	}

	if len(resolved) > 0 {
		opts.Layout = resolved[0].Layout
	}

	wp.Broker.Log("worker", "info", fmt.Sprintf("[W%d] Rendering Kompilasi %s (%d klip)", workerID, fileName, total))
	encoder := resolveAutoEncoder(opts.Encoder, depSt.Encoders)
	info, err := RenderCompilation(ctx, CompileInput{
		FFmpegPath:     depSt.FFmpegPath,
		FFprobePath:    depSt.FFprobePath,
		OutputPath:     outPath,
		WorkDir:        workDir,
		Title:          job.Title,
		Mode:           opts.Mode,
		Segments:       resolved,
		AllRankLabels:  allRankLabels,
		Layout:         opts.Layout,
		Subtitles:      opts.Subtitles,
		AudioNorm:      opts.AudioNorm,
		VocalEnhance:   opts.AudioFX.VocalEnhance,
		VideoFX:        opts.VideoFX,
		BGMPath:        globalBGMPath,
		BGMVolume:      opts.AudioFX.BGMVolume,
		BGMAutoDuck:    opts.AudioFX.AutoDuck,
		BumperDuration: opts.BumperDuration,
		BumperSFXPath:  bumperSfxPath,
		Watermark:      wmCfg,
		Outro:          outroCfg,
		Encoder:        encoder,
		Preset:         opts.Preset,
		CRF:            opts.CRF,
		OnProgress: func(pct float64, stage string) {
			overall := 35.0 + pct*0.64
			if overall > 99 {
				overall = 99
			}
			wp.updateJob(job, "rendering", stage, overall, "")
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		wp.failJob(job, err.Error())
		return
	}
	stopPeek()

	var size int64
	if fi, err := os.Stat(outPath); err == nil {
		size = fi.Size()
	}
	peekPath, peekURL, hasPeek := wp.GrabPeekFrameOnce(ctx, job.ID, outPath, math.Max(0.5, info.Duration*0.30))
	var coverPath, coverURL string
	coverDir := filepath.Join(wp.Store.DataDir, "covers")
	_ = os.MkdirAll(coverDir, 0o755)
	candCover := filepath.Join(coverDir, sanitizeFilename(job.ID)+".jpg")
	coverPeak := math.Max(0.5, info.Duration*0.35)
	if covRes, err := PickSharpestCoverFrame(ctx, depSt.FFmpegPath, outPath, 0, info.Duration, coverPeak, candCover); err == nil && covRes.OK {
		coverPath = candCover
		coverURL = fmt.Sprintf("/api/jobs/%s/cover", job.ID)
	}

	now := time.Now()
	doneStage := fmt.Sprintf("Kompilasi Top-%d selesai & siap upload!", total)
	if opts.Mode == "edit_script" {
		doneStage = fmt.Sprintf("Edit-Script (%d segmen) selesai & siap upload!", total)
	}
	if updated, ok := wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
		j.Status = "done"
		j.Stage = doneStage
		j.Progress = 100
		j.OutputPath = outPath
		j.OutputFile = fileName
		j.FileSizeBytes = size
		j.FinalDuration = info.Duration
		t := now
		j.CompletedAt = &t
		if j.ReviewStatus == "" {
			j.ReviewStatus = "pending_review"
		}
		if j.BoardColumn == "" || j.BoardColumn == "render" || j.BoardColumn == "kandidat" {
			j.BoardColumn = "review"
		}
		if hasPeek {
			j.PeekFramePath = peekPath
			j.PeekFrameURL = peekURL
		}
		if coverPath != "" {
			j.CoverFramePath = coverPath
			j.CoverFrameURL = coverURL
		}
	}); ok {
		job = updated
		wp.Broker.Publish("job_update", updated)
	}
	wp.Broker.Log("worker", "success", fmt.Sprintf("Kompilasi selesai: %s (%.1fs, %.2f MB)", fileName, info.Duration, float64(size)/(1024*1024)))
	wp.notifyJobDone(job)
}

func (wp *WorkerPool) processPostEditJob(workerID int, job *model.RenderJob) {
	ctx, cancel := context.WithCancel(context.Background())
	wp.mu.Lock()
	wp.cancels[job.ID] = cancel
	wp.mu.Unlock()
	defer func() {
		cancel()
		wp.mu.Lock()
		delete(wp.cancels, job.ID)
		wp.mu.Unlock()
	}()

	opts := *job.PostEditOpts
	srcJob, ok := wp.Store.GetJob(opts.SourceJobID)
	if !ok || srcJob.OutputPath == "" || !fileExists(srcJob.OutputPath) {
		wp.failJob(job, "File video klip sumber tidak ditemukan")
		return
	}

	var camp *model.Campaign
	if job.CampaignID != "" {
		camp, _ = wp.Store.GetCampaign(job.CampaignID)
	}
	settings := wp.Store.GetSettings()
	workDir := filepath.Join(wp.Store.DataDir, "tmp", job.ID)
	_ = os.MkdirAll(workDir, 0o755)
	defer os.RemoveAll(workDir)

	// Resolve additional SFX cues & optional BGM from Audio Library
	var resolvedSFX []ResolvedSFX
	if wp.Audio != nil {
		for _, c := range opts.SFXCues {
			a, ok := wp.Audio.Get(c.AssetID)
			if !ok || !fileExists(a.FilePath) {
				continue
			}
			vol := c.Volume
			if vol <= 0 {
				vol = 0.95
			}
			resolvedSFX = append(resolvedSFX, ResolvedSFX{
				FilePath: a.FilePath,
				AtSec:    c.AtSec,
				Volume:   vol,
			})
		}
	}
	bgmPath := ""
	if wp.Audio != nil && opts.BGMAssetID != "" {
		if a, ok := wp.Audio.Get(opts.BGMAssetID); ok && fileExists(a.FilePath) {
			bgmPath = a.FilePath
		}
	}

	var outroCfg *model.ClipAssetVideo
	if opts.PreserveOutro && camp != nil && camp.Outro.Enabled && camp.Outro.FilePath != "" && fileExists(camp.Outro.FilePath) {
		cp := camp.Outro
		outroCfg = &cp
	}

	var wmCfg *model.WatermarkConfig
	if opts.Watermark != nil && opts.Watermark.Enabled {
		cp := *opts.Watermark
		if cp.FilePath == "" && camp != nil && camp.Watermark.FilePath != "" {
			cp.FilePath = camp.Watermark.FilePath
		} else if cp.FilePath != "" {
			// Security: confine user/agent-supplied watermark path strictly inside Store.AssetsDir!
			cp.FilePath = filepath.Join(wp.Store.AssetsDir, filepath.Base(cp.FilePath))
		}
		if cp.FilePath != "" && fileExists(cp.FilePath) {
			wmCfg = &cp
		}
	}

	campSlug := sanitizeFilename(job.CampaignName)
	if campSlug == "" {
		campSlug = "clips"
	}
	outDir := filepath.Join(settings.OutputDir, campSlug)
	_ = os.MkdirAll(outDir, 0o755)
	fileName := fmt.Sprintf("%s_edit_%s.mp4", sanitizeFilename(job.Title), job.ID[len(job.ID)-5:])
	outPath := filepath.Join(outDir, fileName)

	nowStart := time.Now()
	if updated, ok := wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
		j.Status = "rendering"
		j.Stage = "Memproses Edit Manual (Trim / +SFX / Watermark)..."
		j.Progress = 12
		j.WorkerID = workerID
		if j.StartedAt == nil {
			t := nowStart
			j.StartedAt = &t
		}
		j.BoardColumn = "render"
	}); ok {
		job = updated
		wp.Broker.Publish("job_update", updated)
	}
	wp.Broker.Log("worker", "info", fmt.Sprintf("[W%d] Post-Edit %s (trim=%.1f-%.1fs, +%d SFX, wm=%v)",
		workerID, fileName, opts.TrimStartSec, opts.TrimEndSec, len(resolvedSFX), wmCfg != nil))

	depSt := wp.Deps.GetStatus()
	encoder := resolveAutoEncoder(settings.DefaultEncoder, depSt.Encoders)
	info, err := RenderPostEdit(ctx, PostEditInput{
		FFmpegPath:     depSt.FFmpegPath,
		FFprobePath:    depSt.FFprobePath,
		SourceMP4:      srcJob.OutputPath,
		OutputPath:     outPath,
		WorkDir:        workDir,
		TrimStartSec:   opts.TrimStartSec,
		TrimEndSec:     opts.TrimEndSec,
		PreserveOutro:  opts.PreserveOutro,
		SourceHadOutro: srcJob.Compliance.OutroApplied,
		Outro:          outroCfg,
		Watermark:      wmCfg,
		SFXCues:        resolvedSFX,
		BGMPath:        bgmPath,
		BGMVolume:      opts.BGMVolume,
		BGMFadeInSec:   opts.BGMFadeInSec,
		BGMFadeOutSec:  opts.BGMFadeOutSec,
		BGMAutoDuck:    opts.BGMAutoDuck,
		AudioNorm:      opts.AudioNorm,
		VocalEnhance:   opts.VocalEnhance,
		Speed:          opts.Speed,
		Encoder:        encoder,
		Preset:         settings.DefaultPreset,
		CRF:            settings.DefaultCRF,
		OnProgress: func(pct float64, speed string) {
			overall := 12.0 + pct*0.87
			if overall > 99 {
				overall = 99
			}
			wp.updateJob(job, "rendering", fmt.Sprintf("Rendering Edit Manual (%.0f%%) %s", pct, speed), overall, speed)
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		wp.failJob(job, err.Error())
		return
	}

	var size int64
	if fi, err := os.Stat(outPath); err == nil {
		size = fi.Size()
	}
	peekPath, peekURL, hasPeek := wp.GrabPeekFrameOnce(ctx, job.ID, outPath, math.Max(0.5, info.Duration*0.30))
	now := time.Now()
	if updated, ok := wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
		j.Status = "done"
		j.Stage = fmt.Sprintf("Edit manual selesai (+%d SFX) & siap upload!", len(resolvedSFX))
		j.Progress = 100
		j.OutputPath = outPath
		j.OutputFile = fileName
		j.FileSizeBytes = size
		j.FinalDuration = info.Duration
		t := now
		j.CompletedAt = &t
		if j.ReviewStatus == "" {
			j.ReviewStatus = "pending_review"
		}
		if j.BoardColumn == "" || j.BoardColumn == "render" || j.BoardColumn == "kandidat" {
			j.BoardColumn = "review"
		}
		if hasPeek {
			j.PeekFramePath = peekPath
			j.PeekFrameURL = peekURL
		}
		if wmCfg != nil {
			j.Compliance.WatermarkApplied = true
			j.Compliance.Warnings = filterOutWatermarkWarnings(j.Compliance.Warnings)
		}
		if outroCfg != nil {
			j.Compliance.OutroApplied = true
			j.Compliance.OutroClean = true
		}
	}); ok {
		job = updated
		wp.Broker.Publish("job_update", updated)
	}
	wp.Broker.Log("worker", "success", fmt.Sprintf("Post-Edit selesai: %s (%.1fs, %.2f MB)", fileName, info.Duration, float64(size)/(1024*1024)))
	wp.notifyJobDone(job)
}

func (wp *WorkerPool) inferCandidateMomentType(proj *model.Project, opts model.RenderOptions) string {
	if proj == nil {
		return "hype"
	}
	if opts.CandidateID != "" {
		for _, c := range proj.Candidates {
			if c.ID == opts.CandidateID && strings.TrimSpace(c.MomentType) != "" {
				return strings.ToLower(strings.TrimSpace(c.MomentType))
			}
		}
	}
	mid := (opts.StartSec + opts.EndSec) / 2
	for _, c := range proj.Candidates {
		if mid >= c.StartSec && mid <= c.EndSec && strings.TrimSpace(c.MomentType) != "" {
			return strings.ToLower(strings.TrimSpace(c.MomentType))
		}
	}
	return "hype"
}

func (wp *WorkerPool) resolveSFXCues(cfg model.AudioFXConfig, peakOffset, clipDur float64) []ResolvedSFX {
	if wp.Audio == nil {
		return nil
	}
	var cues []model.SFXCue
	switch cfg.SFXAutoPreset {
	case "meme_punch":
		cues = []model.SFXCue{
			{AssetID: "sfx-whoosh", AtSec: 0.08, Volume: 0.75},
			{AssetID: "sfx-boom", AtPeak: true, Volume: 1.0},
			{AssetID: "sfx-ding", AtSec: math.Min(clipDur-1.0, peakOffset+1.6), Volume: 0.70},
		}
	case "hype_epic":
		cues = []model.SFXCue{
			{AssetID: "sfx-riser", AtSec: math.Max(0.1, peakOffset-1.7), Volume: 0.75},
			{AssetID: "sfx-bassdrop", AtPeak: true, Volume: 1.05},
		}
	case "kaget_alert":
		cues = []model.SFXCue{
			{AssetID: "sfx-alert", AtPeak: true, Volume: 0.95},
			{AssetID: "sfx-boom", AtSec: math.Min(clipDur-0.6, peakOffset+0.35), Volume: 0.90},
		}
	case "custom":
		cues = cfg.SFXCues
	default:
		// Also include any explicit custom cues if user added them
		if len(cfg.SFXCues) > 0 {
			cues = cfg.SFXCues
		}
	}

	var out []ResolvedSFX
	for _, c := range cues {
		a, ok := wp.Audio.Get(c.AssetID)
		if !ok || !fileExists(a.FilePath) {
			continue
		}
		at := c.AtSec
		if c.AtPeak {
			at = peakOffset
		}
		vol := c.Volume
		if vol <= 0 {
			vol = 0.85
		}
		out = append(out, ResolvedSFX{
			FilePath: a.FilePath,
			AtSec:    at,
			Volume:   vol,
		})
	}
	return out
}

func (wp *WorkerPool) PeekFramePath(jobID string) string {
	dir := filepath.Join(wp.Store.DataDir, "peeks")
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, sanitizeFilename(jobID)+".jpg")
}

func (wp *WorkerPool) loadProjectScenes(proj *model.Project) []float64 {
	if proj == nil {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(wp.Store.ProjectDir(proj.ID), "scenes.json"))
	if err != nil {
		return nil
	}
	var wrapped struct {
		Cuts []float64 `json:"cuts"`
	}
	if json.Unmarshal(raw, &wrapped) == nil && len(wrapped.Cuts) > 0 {
		return wrapped.Cuts
	}
	var plain []float64
	if json.Unmarshal(raw, &plain) == nil && len(plain) > 0 {
		return plain
	}
	return nil
}

func cuesHaveWordTimingsInRange(cues []model.TranscriptCue, start, end float64) bool {
	for _, c := range cues {
		if c.End < start || c.Start > end {
			continue
		}
		if len(c.Words) > 0 {
			return true
		}
	}
	return false
}

// maybeTranscribeWordTimings upgrades clip-window VTT cues with true word timestamps from local Whisper
// when installed, preserving speaker labels and caching unavailability so absent sidecars cost zero overhead.
func (wp *WorkerPool) maybeTranscribeWordTimings(
	ctx context.Context,
	ffmpegPath, mediaPath, workDir string,
	seekStart, clipDur, origStart, origEnd float64,
	existing []model.TranscriptCue,
) []model.TranscriptCue {
	if wp.whisperUnavailable.Load() || ffmpegPath == "" || mediaPath == "" || clipDur <= 0.5 {
		return existing
	}
	if cuesHaveWordTimingsInRange(existing, origStart, origEnd) {
		return existing
	}
	wavPath := filepath.Join(workDir, fmt.Sprintf("whisper_%d.wav", wp.jobSeq.Add(1)))
	defer os.Remove(wavPath)
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	if seekStart > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", seekStart))
	}
	args = append(args,
		"-t", fmt.Sprintf("%.3f", clipDur),
		"-i", mediaPath,
		"-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le",
		wavPath,
	)
	if err := exec.CommandContext(cctx, ffmpegPath, args...).Run(); err != nil {
		return existing
	}
	res, err := analyzer.TranscribeWordTimings(ctx, wavPath, origStart, origEnd, "id")
	if err != nil || res == nil {
		return existing
	}
	if res.Engine == "fallback_vtt" {
		wp.whisperUnavailable.Store(true)
		return existing
	}
	if len(res.Cues) == 0 {
		return existing
	}
	// Preserve diarized speaker labels by maximum timestamp overlap with existing cues
	for i := range res.Cues {
		bestSpk := ""
		bestOverlap := 0.0
		for _, ec := range existing {
			if ec.Speaker == "" {
				continue
			}
			ov := math.Min(res.Cues[i].End, ec.End) - math.Max(res.Cues[i].Start, ec.Start)
			if ov > bestOverlap {
				bestOverlap = ov
				bestSpk = ec.Speaker
			}
		}
		if bestSpk != "" {
			res.Cues[i].Speaker = bestSpk
		}
	}
	return res.Cues
}

// GrabPeekFrameOnce extracts a 360px JPEG thumbnail atomically via .tmp rename and returns (path, url, ok).
// Never mutates caller's RenderJob pointer so concurrent goroutines stay 100% race-free!
func (wp *WorkerPool) GrabPeekFrameOnce(ctx context.Context, jobID, mediaPath string, seekSec float64) (string, string, bool) {
	if jobID == "" || mediaPath == "" || !fileExists(mediaPath) {
		return "", "", false
	}
	ff := wp.Deps.GetStatus().FFmpegPath
	if ff == "" {
		return "", "", false
	}
	if seekSec < 0 {
		seekSec = 0
	}
	dest := wp.PeekFramePath(jobID)
	tmp := dest + fmt.Sprintf(".%d.tmp.jpg", wp.jobSeq.Add(1))
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-ss", fmt.Sprintf("%.2f", seekSec),
		"-i", mediaPath,
		"-frames:v", "1",
		"-vf", "scale=360:-2",
		"-q:v", "4",
		tmp,
	}
	if err := exec.CommandContext(cctx, ff, args...).Run(); err != nil {
		_ = os.Remove(tmp)
		return "", "", false
	}
	if fi, err := os.Stat(tmp); err != nil || fi.Size() < 256 {
		_ = os.Remove(tmp)
		return "", "", false
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return "", "", false
	}
	return dest, fmt.Sprintf("/api/jobs/%s/peek", jobID), true
}

// runPeekLoop grabs a mid-render still frame immediately (3s) and every 30s while FFmpeg encodes,
// so the Beranda "Sedang render" panel can show a live current-frame peek thumbnail!
func (wp *WorkerPool) runPeekLoop(ctx context.Context, jobID, sourcePath string, seekStart, clipDur float64) {
	if jobID == "" || sourcePath == "" || !fileExists(sourcePath) {
		return
	}
	grab := func(frac float64) {
		if frac < 0.05 {
			frac = 0.05
		}
		if frac > 0.92 {
			frac = 0.92
		}
		at := seekStart + clipDur*frac
		if dest, url, ok := wp.GrabPeekFrameOnce(ctx, jobID, sourcePath, at); ok {
			if updated, exists := wp.Store.UpdateJob(jobID, func(j *model.RenderJob) {
				j.PeekFramePath = dest
				j.PeekFrameURL = url
			}); exists {
				wp.Broker.Publish("job_update", updated)
			}
		}
	}

	// Quick initial peek so UI doesn't wait 30s for the first thumbnail
	select {
	case <-ctx.Done():
		return
	case <-time.After(3 * time.Second):
		grab(0.15)
	}

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			frac := 0.5
			if latest, ok := wp.Store.GetJob(jobID); ok && latest.Progress > 0 {
				frac = latest.Progress / 100.0
			}
			grab(frac)
		}
	}
}

func (wp *WorkerPool) updateJob(job *model.RenderJob, status, stage string, progress float64, speed string) {
	if job == nil {
		return
	}
	if updated, ok := wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
		j.Status = status
		j.Stage = stage
		j.Progress = progress
		if speed != "" {
			j.Speed = speed
		}
	}); ok {
		wp.Broker.Publish("job_update", updated)
	}
}

func (wp *WorkerPool) notifyJobDone(job *model.RenderJob) {
	if wh := strings.TrimSpace(wp.Store.GetSettings().NotifyWebhookURL); wh != "" {
		go notify.Send(wh, "render_done",
			fmt.Sprintf("✅ Klip Selesai: %s", job.Title),
			fmt.Sprintf("Campaign: %s | Durasi: %.1fs | Ukuran: %.2f MB\nSiap direview & upload di https://klip.breakthematrix.id",
				job.CampaignName, job.FinalDuration, float64(job.FileSizeBytes)/(1024*1024)),
		)
	}
}

func (wp *WorkerPool) failJob(job *model.RenderJob, errMsg string) {
	if job == nil {
		return
	}
	if updated, ok := wp.Store.UpdateJob(job.ID, func(j *model.RenderJob) {
		j.Status = "error"
		j.Stage = "Gagal render"
		j.Error = errMsg
	}); ok {
		job = updated
		wp.Broker.Publish("job_update", updated)
	}
	wp.Broker.Log("worker", "error", fmt.Sprintf("Render gagal (%s): %s", job.Title, errMsg))
	if wh := strings.TrimSpace(wp.Store.GetSettings().NotifyWebhookURL); wh != "" {
		go notify.Send(wh, "render_error",
			fmt.Sprintf("❌ Render Gagal: %s", job.Title),
			fmt.Sprintf("Campaign: %s\nError: %s", job.CampaignName, errMsg),
		)
	}
}

func filterOutWatermarkWarnings(warnings []string) []string {
	if len(warnings) == 0 {
		return warnings
	}
	var out []string
	for _, w := range warnings {
		if strings.Contains(strings.ToLower(w), "watermark") {
			continue
		}
		out = append(out, w)
	}
	return out
}

func evaluateCompliance(opts model.RenderOptions, camp *model.Campaign) model.ComplianceCheck {
	hasFX := opts.AudioFX.BGMAssetID != "" ||
		(opts.AudioFX.SFXAutoPreset != "" && opts.AudioFX.SFXAutoPreset != "none") ||
		len(opts.AudioFX.SFXCues) > 0 ||
		(opts.VideoFX.ColorPreset != "" && opts.VideoFX.ColorPreset != "none") ||
		(opts.VideoFX.MotionPreset != "" && opts.VideoFX.MotionPreset != "none")

	c := model.ComplianceCheck{
		HasValueAdd: opts.Subtitles.Enabled || strings.TrimSpace(opts.HookText) != "" || opts.Layout.CropMode != "original" || hasFX,
	}
	if camp == nil {
		return c
	}

	if opts.UseWatermark && camp.Watermark.Enabled {
		if camp.Watermark.FilePath != "" && fileExists(camp.Watermark.FilePath) {
			c.WatermarkApplied = true
		} else {
			c.Warnings = append(c.Warnings, "Watermark campaign belum di-upload!")
		}
	}

	if opts.UseOutro && camp.Outro.Enabled {
		if camp.Outro.FilePath != "" && fileExists(camp.Outro.FilePath) {
			c.OutroApplied = true
			c.OutroClean = !camp.Watermark.OnOutro
		} else {
			c.Warnings = append(c.Warnings, "Video template Outro (3 detik) belum di-upload!")
		}
	}

	if len(camp.Hashtags) > 0 {
		c.HashtagsReady = true
	}
	if !c.HasValueAdd {
		c.Warnings = append(c.Warnings, "Tambahkan subtitle, hook text, FX/SFX, atau layout split agar bukan reupload mentah!")
	}
	return c
}

func buildPostKit(title, hook string, camp *model.Campaign) (caption string, hashtags string) {
	lead := strings.TrimSpace(hook)
	if lead == "" {
		lead = title
	}
	if camp == nil {
		return lead, ""
	}
	hashtags = strings.Join(camp.Hashtags, " ")
	var lines []string
	lines = append(lines, lead)
	if len(camp.SocialMentions) > 0 {
		lines = append(lines, "Credit: "+strings.Join(camp.SocialMentions, " "))
	}
	if hashtags != "" {
		lines = append(lines, hashtags)
	}
	return strings.Join(lines, "\n\n"), hashtags
}

var nonAlnumRe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func sanitizeFilename(s string) string {
	s = strings.TrimSpace(s)
	s = nonAlnumRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	if len(s) > 48 {
		s = s[:48]
	}
	if s == "" {
		return "clip"
	}
	return s
}

func formatRange(start, end float64) string {
	f := func(sec float64) string {
		t := int(sec)
		m := t / 60
		s := t % 60
		return fmt.Sprintf("%02d:%02d", m, s)
	}
	return f(start) + "-" + f(end)
}
