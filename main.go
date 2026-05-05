package main

import (
	"flag"
	"log"
	"net/http"
	"os"

	"obscure.computer/tangerine/api"
	"obscure.computer/tangerine/m3u"
	"obscure.computer/tangerine/scheduler"
	"obscure.computer/tangerine/store"
)

func main() {
	dbPath := flag.String("db", "tangerine.db", "Path to SQLite database")
	recordingsDir := flag.String("recordings", "./recordings", "Directory to store recordings")
	m3uURL := flag.String("m3u", "https://iptv-org.github.io/iptv/cities/usphx.m3u", "M3U playlist URL")
	addr := flag.String("addr", ":8080", "Listen address")
	ffmpegPath := flag.String("ffmpeg", "", "Path to ffmpeg binary (default: ffmpeg in PATH)")
	flag.Parse()

	if err := os.MkdirAll(*recordingsDir, 0755); err != nil {
		log.Fatalf("failed to create recordings dir: %v", err)
	}

	db, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("failed to open db: %v", err)
	}
	defer db.Close()

	parser := m3u.NewParser(*m3uURL)
	sched := scheduler.New(db, *recordingsDir, *ffmpegPath)

	// Refresh channels on startup
	log.Println("Fetching M3U channels...")
	if err := parser.RefreshChannels(db); err != nil {
		log.Printf("warn: failed to refresh channels: %v", err)
	} else {
		log.Println("Channels loaded.")
	}

	// Load and start scheduled recordings
	if err := sched.LoadAll(); err != nil {
		log.Fatalf("failed to load schedules: %v", err)
	}
	sched.Start()
	defer sched.Stop()

	h := api.NewHandler(db, sched, parser, *recordingsDir)

	mux := http.NewServeMux()

	// Channels
	mux.HandleFunc("GET /api/channels", h.ListChannels)
	mux.HandleFunc("POST /api/channels/refresh", h.RefreshChannels)
	mux.HandleFunc("GET /api/channels/{id}/stream", h.StreamChannel)

	// Schedules
	mux.HandleFunc("GET /api/schedules", h.ListSchedules)
	mux.HandleFunc("POST /api/schedules", h.CreateSchedule)
	mux.HandleFunc("PUT /api/schedules/{id}", h.UpdateSchedule)
	mux.HandleFunc("DELETE /api/schedules/{id}", h.DeleteSchedule)

	// Recordings
	mux.HandleFunc("GET /api/recordings", h.ListRecordings)
	mux.HandleFunc("DELETE /api/recordings/{id}", h.DeleteRecording)

	// File streaming — uses http.ServeFile which handles Range requests for seeking
	mux.HandleFunc("GET /recordings/{id}/stream", h.StreamRecording)

	log.Printf("tangerine server listening on %s", *addr)
	if err := http.ListenAndServe(*addr, corsMiddleware(mux)); err != nil {
		log.Fatalf("server error: %v", err)
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
