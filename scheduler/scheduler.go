package scheduler

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"obscure.computer/tangerine/store"
	"github.com/robfig/cron/v3"
)

type Scheduler struct {
	mu          sync.Mutex
	cron        *cron.Cron
	entries     map[int]cron.EntryID // scheduleID -> cron entry ID
	activeProcs map[int64]*exec.Cmd  // recordingID -> ffmpeg process
	store       *store.Store
	outputDir   string
	ffmpegPath  string
}

func New(s *store.Store, outputDir, ffmpegPath string) *Scheduler {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	return &Scheduler{
		cron:        cron.New(),
		entries:     make(map[int]cron.EntryID),
		activeProcs: make(map[int64]*exec.Cmd),
		store:       s,
		outputDir:   outputDir,
		ffmpegPath:  ffmpegPath,
	}
}

func (s *Scheduler) Start() {
	s.cron.Start()
}

func (s *Scheduler) Stop() {
	s.cron.Stop()
}

// LoadAll reads all enabled schedules from the DB and registers them.
func (s *Scheduler) LoadAll() error {
	schedules, err := s.store.GetSchedules()
	if err != nil {
		return err
	}
	for _, sc := range schedules {
		if sc.Enabled {
			if err := s.Register(sc); err != nil {
				log.Printf("warn: failed to register schedule %d (%s): %v", sc.ID, sc.Name, err)
			}
		}
	}
	return nil
}

// Register adds a schedule to the cron runner.
func (s *Scheduler) Register(sc store.Schedule) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Remove existing entry if there is one
	if entryID, ok := s.entries[sc.ID]; ok {
		s.cron.Remove(entryID)
	}

	entryID, err := s.cron.AddFunc(sc.CronExpr, func() {
		s.record(sc)
	})
	if err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", sc.CronExpr, err)
	}

	s.entries[sc.ID] = entryID
	log.Printf("scheduled: %s [%s] every %s", sc.Name, sc.ChannelName, sc.CronExpr)
	return nil
}

// Unregister removes a schedule from the cron runner.
func (s *Scheduler) Unregister(scheduleID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entryID, ok := s.entries[scheduleID]; ok {
		s.cron.Remove(entryID)
		delete(s.entries, scheduleID)
	}
}

// record is called by cron — starts an ffmpeg process for the given schedule.
func (s *Scheduler) record(sc store.Schedule) {
	ch, err := s.store.GetChannel(sc.ChannelID)
	if err != nil {
		log.Printf("record: channel %d not found for schedule %d: %v", sc.ChannelID, sc.ID, err)
		return
	}

	// Build output path: recordings/{show_name}/{YYYY-MM-DD_HH-MM}.mkv
	showDir := filepath.Join(s.outputDir, sanitize(sc.Name))
	if err := os.MkdirAll(showDir, 0755); err != nil {
		log.Printf("record: mkdir failed: %v", err)
		return
	}
	filename := time.Now().Format("2006-01-02_15-04") + ".mkv"
	outPath := filepath.Join(showDir, filename)

	schedID := sc.ID
	rec := store.Recording{
		ScheduleID: &schedID,
		ChannelID:  sc.ChannelID,
		Name:       sc.Name,
		Filepath:   outPath,
	}

	recID, err := s.store.CreateRecording(rec)
	if err != nil {
		log.Printf("record: failed to create recording row: %v", err)
		return
	}

	log.Printf("recording START: %s → %s (duration: %ds)", sc.Name, outPath, sc.DurationSeconds)

	cmd := exec.Command(s.ffmpegPath,
		"-y",                                         // overwrite
		"-i", ch.URL,                                 // input stream
		"-t", fmt.Sprintf("%d", sc.DurationSeconds),  // duration
		"-c", "copy",                                 // no transcode, fast
		"-movflags", "+faststart",
		outPath,
	)

	s.mu.Lock()
	s.activeProcs[recID] = cmd
	s.mu.Unlock()

	if err := cmd.Start(); err != nil {
		log.Printf("record: ffmpeg start failed: %v", err)
		_ = s.store.FinishRecording(recID, "failed", 0)
		return
	}

	waitErr := cmd.Wait()

	s.mu.Lock()
	delete(s.activeProcs, recID)
	s.mu.Unlock()

	status := "completed"
	if waitErr != nil {
		// ffmpeg exits non-zero when killed or errors; check if file exists and has content
		status = "failed"
		log.Printf("record: ffmpeg exited: %v", waitErr)
	}

	var sizeBytes int64
	if fi, err := os.Stat(outPath); err == nil {
		sizeBytes = fi.Size()
		if sizeBytes > 0 {
			status = "completed"
		}
	}

	if err := s.store.FinishRecording(recID, status, sizeBytes); err != nil {
		log.Printf("record: failed to finish recording row: %v", err)
	}

	log.Printf("recording %s: %s (%d bytes)", status, sc.Name, sizeBytes)
}

// sanitize makes a string safe for use as a directory name.
func sanitize(s string) string {
	replacer := strings.NewReplacer(
		"/", "-", "\\", "-", ":", "-", "*", "-",
		"?", "", "\"", "", "<", "", ">", "", "|", "-",
	)
	return strings.TrimSpace(replacer.Replace(s))
}
