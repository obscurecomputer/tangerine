package api

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"obscure.computer/tangerine/m3u"
	"obscure.computer/tangerine/scheduler"
	"obscure.computer/tangerine/store"
)

var uriAttrRe = regexp.MustCompile(`URI="([^"]+)"`)

type Handler struct {
	store         *store.Store
	scheduler     *scheduler.Scheduler
	parser        *m3u.Parser
	recordingsDir string
}

func NewHandler(s *store.Store, sched *scheduler.Scheduler, parser *m3u.Parser, recordingsDir string) *Handler {
	return &Handler{store: s, scheduler: sched, parser: parser, recordingsDir: recordingsDir}
}

// --- Channels ---

func (h *Handler) ListChannels(w http.ResponseWriter, r *http.Request) {
	channels, err := h.store.GetChannels()
	if err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, channels)
}

func (h *Handler) RefreshChannels(w http.ResponseWriter, r *http.Request) {
	if err := h.parser.RefreshChannels(h.store); err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}
	h.ListChannels(w, r)
}

// --- Schedules ---

func (h *Handler) ListSchedules(w http.ResponseWriter, r *http.Request) {
	schedules, err := h.store.GetSchedules()
	if err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, schedules)
}

func (h *Handler) CreateSchedule(w http.ResponseWriter, r *http.Request) {
	var sc store.Schedule
	if err := json.NewDecoder(r.Body).Decode(&sc); err != nil {
		jsonError(w, err, http.StatusBadRequest)
		return
	}

	id, err := h.store.CreateSchedule(sc)
	if err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}
	sc.ID = int(id)

	// Look up channel name for the response
	if ch, err := h.store.GetChannel(sc.ChannelID); err == nil {
		sc.ChannelName = ch.Name
	}

	if sc.Enabled {
		if err := h.scheduler.Register(sc); err != nil {
			log.Printf("warn: schedule %d registered in DB but cron failed: %v", sc.ID, err)
		}
	}

	jsonOK(w, sc)
}

func (h *Handler) UpdateSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		jsonError(w, err, http.StatusBadRequest)
		return
	}

	var sc store.Schedule
	if err := json.NewDecoder(r.Body).Decode(&sc); err != nil {
		jsonError(w, err, http.StatusBadRequest)
		return
	}
	sc.ID = id

	if err := h.store.UpdateSchedule(sc); err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}

	h.scheduler.Unregister(id)
	if sc.Enabled {
		if ch, err := h.store.GetChannel(sc.ChannelID); err == nil {
			sc.ChannelName = ch.Name
		}
		if err := h.scheduler.Register(sc); err != nil {
			log.Printf("warn: updated schedule %d cron failed: %v", sc.ID, err)
		}
	}

	jsonOK(w, sc)
}

func (h *Handler) DeleteSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		jsonError(w, err, http.StatusBadRequest)
		return
	}

	h.scheduler.Unregister(id)
	if err := h.store.DeleteSchedule(id); err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// --- Recordings ---

func (h *Handler) ListRecordings(w http.ResponseWriter, r *http.Request) {
	recordings, err := h.store.GetRecordings()
	if err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, recordings)
}

func (h *Handler) StreamRecording(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		jsonError(w, err, http.StatusBadRequest)
		return
	}

	rec, err := h.store.GetRecording(id)
	if err != nil {
		jsonError(w, err, http.StatusNotFound)
		return
	}

	// ServeFile handles Range headers automatically — seeking works on mobile.
	http.ServeFile(w, r, rec.Filepath)
}

func (h *Handler) DeleteRecording(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		jsonError(w, err, http.StatusBadRequest)
		return
	}

	rec, err := h.store.DeleteRecording(id)
	if err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}

	// Best-effort delete the actual file
	if err := os.Remove(rec.Filepath); err != nil && !os.IsNotExist(err) {
		log.Printf("warn: failed to delete file %s: %v", rec.Filepath, err)
	}

	w.WriteHeader(http.StatusNoContent)
}

// StreamChannel - rewrite HLS playlists, passthrough everything else
func (h *Handler) StreamChannel(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		jsonError(w, err, http.StatusBadRequest)
		return
	}

	ch, err := h.store.GetChannel(id)
	if err != nil {
		jsonError(w, err, http.StatusNotFound)
		return
	}

	h.proxyHLS(w, r, ch.URL)
}

func (h *Handler) proxyHLS(w http.ResponseWriter, r *http.Request, upstreamURL string) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL, nil)
	if err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		jsonError(w, err, http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	contentType := resp.Header.Get("Content-Type")
	isHLS := strings.Contains(contentType, "mpegurl") ||
		strings.Contains(contentType, "x-mpegurl") ||
		strings.HasSuffix(strings.Split(upstreamURL, "?")[0], ".m3u8")

	if !isHLS {
		// Binary segment — passthrough directly
		for _, key := range []string{"Content-Type", "Content-Length", "Content-Range"} {
			if v := resp.Header.Get(key); v != "" {
				w.Header().Set(key, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
		return
	}

	// It's an HLS playlist — rewrite URLs
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		jsonError(w, err, http.StatusBadGateway)
		return
	}

	base, err := url.Parse(upstreamURL)
	if err != nil {
		jsonError(w, err, http.StatusInternalServerError)
		return
	}

	rewritten := rewriteM3U8(string(body), base)

	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(resp.StatusCode)
	w.Write([]byte(rewritten))
}

// rewriteM3U8 makes all relative URLs in a playlist absolute.
func rewriteM3U8(body string, base *url.URL) string {
	var out strings.Builder
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)

		if trimmed == "" || (strings.HasPrefix(trimmed, "#") && !strings.Contains(trimmed, "URI=\"")) {
			out.WriteString(line + "\n")
			continue
		}

		if strings.HasPrefix(trimmed, "#") && strings.Contains(trimmed, "URI=\"") {
			out.WriteString(rewriteURIAttr(trimmed, base) + "\n")
			continue
		}

		out.WriteString(resolveURL(trimmed, base) + "\n")
	}
	return out.String()
}

func resolveURL(raw string, base *url.URL) string {
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return base.ResolveReference(ref).String()
}

func rewriteURIAttr(line string, base *url.URL) string {
	return uriAttrRe.ReplaceAllStringFunc(line, func(match string) string {
		inner := match[5 : len(match)-1] // strip URI=" and "
		return `URI="` + resolveURL(inner, base) + `"`
	})
}

// --- Helpers ---

func pathID(r *http.Request, key string) (int, error) {
	return strconv.Atoi(r.PathValue(key))
}

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, err error, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}
