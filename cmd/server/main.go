// Command server exposes a small HTTP endpoint that sits between a phone
// shortcut and MeTube.
//
// It answers one question before anything is downloaded — "do I already have
// this?" — and afterwards files the finished download into a Navidrome
// playlist. The design goal throughout is to do as little work as possible on
// very modest hardware: the cheap checks run first, and the background worker
// stays completely idle whenever there is nothing in flight.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/deezer"
	"github.com/MrT-coder/songkey/internal/metube"
	"github.com/MrT-coder/songkey/internal/navidrome"
	"github.com/MrT-coder/songkey/internal/notify"
	"github.com/MrT-coder/songkey/internal/tidy"
	"github.com/MrT-coder/songkey/internal/youtube"
)

// maxPendingAttempts bounds how many worker passes look for a download before
// giving up on it, so a failed or blocked download cannot be polled forever.
//
// At the default one-minute interval this is roughly two hours of patience.
// That is deliberately generous: when something upstream is broken — a stalled
// MeTube download, a library scan that cannot run — a shorter window discards
// the record of the download before anyone has had a chance to notice.
const maxPendingAttempts = 120

type config struct {
	listenAddr       string
	apiToken         string
	dataPath         string
	navidromeURL     string
	navidromeUser    string
	navidromePass    string
	playlistName     string
	metubeURL        string
	metubeQuality    string
	metubeFormat     string
	metubeFolder     string
	musicDir         string
	artistAliases    map[string]string
	ytdlpBinary      string
	maxPlaylistItems int
	ntfyURL          string
	workerInterval   time.Duration
	reconcileEvery   time.Duration
	watchEvery       time.Duration
	retryDelays      []time.Duration
}

func loadConfig() (config, error) {
	c := config{
		listenAddr:       env("LISTEN_ADDR", ":8090"),
		apiToken:         os.Getenv("API_TOKEN"),
		dataPath:         env("DATA_PATH", "/data/catalog.json"),
		navidromeURL:     strings.TrimRight(os.Getenv("NAVIDROME_URL"), "/"),
		navidromeUser:    os.Getenv("NAVIDROME_USER"),
		navidromePass:    os.Getenv("NAVIDROME_PASS"),
		playlistName:     env("NAVIDROME_PLAYLIST", "songkey"),
		metubeURL:        strings.TrimRight(env("METUBE_URL", "http://host.docker.internal:8081"), "/"),
		metubeQuality:    env("METUBE_QUALITY", "best"),
		metubeFormat:     env("METUBE_FORMAT", "mp3"),
		metubeFolder:     os.Getenv("METUBE_FOLDER"),
		musicDir:         os.Getenv("MUSIC_DIR"),
		ytdlpBinary:      env("YTDLP_BIN", "yt-dlp"),
		maxPlaylistItems: envInt("PLAYLIST_MAX_ITEMS", 100),
		ntfyURL:          os.Getenv("NTFY_URL"),
		workerInterval:   envDuration("WORKER_INTERVAL", 60*time.Second),
		reconcileEvery:   envDuration("RECONCILE_INTERVAL", time.Hour),
		watchEvery:       envDuration("METUBE_WATCH_INTERVAL", 5*time.Minute),
	}

	delays, err := parseDelays(env("RETRY_DELAYS", "10m,1h,6h,24h"))
	if err != nil {
		return c, fmt.Errorf("RETRY_DELAYS: %w", err)
	}
	c.retryDelays = delays
	if c.artistAliases, err = parseAliases(os.Getenv("ARTIST_ALIASES")); err != nil {
		return c, fmt.Errorf("ARTIST_ALIASES: %w", err)
	}

	var missing []string
	if c.navidromeURL == "" {
		missing = append(missing, "NAVIDROME_URL")
	}
	if c.navidromeUser == "" {
		missing = append(missing, "NAVIDROME_USER")
	}
	if c.navidromePass == "" {
		missing = append(missing, "NAVIDROME_PASS")
	}
	if len(missing) > 0 {
		return c, fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	return c, nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	return fallback
}

// parseDelays reads a comma-separated list of waits. "0" means no retries.
func parseDelays(v string) ([]time.Duration, error) {
	if strings.TrimSpace(v) == "0" {
		return nil, nil
	}
	var out []time.Duration
	for _, part := range strings.Split(v, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(part))
		if err != nil {
			return nil, err
		}
		if d <= 0 {
			return nil, fmt.Errorf("%q is not a positive duration", part)
		}
		out = append(out, d)
	}
	return out, nil
}

// server holds everything the handlers and the worker share.
type server struct {
	cfg      config
	cat      *catalog.Catalog
	nd       *navidrome.Client
	mt       *metube.Client
	probe    *youtube.Prober
	notifier *notify.Notifier

	// probeSem serializes yt-dlp runs, ours and the ones MeTube starts when it is
	// handed a link; see processAdd.
	probeSem chan struct{}

	// guard rate-limits wrong tokens; see authorize.
	guard *authGuard

	// playlistMu keeps the worker and the reconciler from editing the playlist at
	// the same moment, which is how a song would end up in it twice.
	playlistMu sync.Mutex

	// targetMu does the same for the extra playlists a request may name.
	targetMu sync.Mutex

	// expandMu keeps a target asked for while a playlist is being turned into
	// jobs from reaching only some of its songs.
	expandMu sync.Mutex

	// playlistID is the main playlist, resolved once at startup.
	playlistID string

	// scanWarned keeps the missing-admin-rights notice from repeating on
	// every worker pass.
	scanWarned bool

	// albums is where real albums are looked up; nil leaves tags to what YouTube
	// and the library say.
	albums tidy.Catalogue

	// recent are the tags given lately, which the library may not list yet.
	recent []tidy.Entry

	// retagged asks for a scan, because a file changed after the last one.
	retagged bool

	// filedSinceIdle counts tracks filed since the pending queue was last
	// empty, so one notification can cover a whole batch.
	filedSinceIdle int

	// batchMu and batchTold keep a playlist summary from being sent twice.
	batchMu   sync.Mutex
	batchTold map[string]string
}

// version is set at build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	log.SetFlags(log.Ldate | log.Ltime)
	log.Printf("songkey %s", version)

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("configuration: %v", err)
	}

	cat, err := catalog.Load(cfg.dataPath)
	if err != nil {
		log.Fatalf("loading catalog: %v", err)
	}

	s := &server{
		cfg:      cfg,
		cat:      cat,
		nd:       navidrome.New(cfg.navidromeURL, cfg.navidromeUser, cfg.navidromePass, 30*time.Second),
		mt:       metube.New(cfg.metubeURL, cfg.metubeQuality, cfg.metubeFormat, cfg.metubeFolder, 20*time.Second),
		probe:    youtube.NewProber(cfg.ytdlpBinary, 45*time.Second),
		notifier: notify.New(cfg.ntfyURL),
		probeSem: make(chan struct{}, 1),
		albums:   deezer.New(deezer.DefaultURL, 15*time.Second),
		// Ten wrong tokens in ten minutes lock a client out for fifteen.
		guard: newAuthGuard(10, 10*time.Minute, 15*time.Minute),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Generous: on a cold boot this waits for Navidrome to finish starting.
	startupCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	if err := s.waitForNavidrome(startupCtx); err != nil {
		log.Fatalf("cannot reach Navidrome at %s: %v", cfg.navidromeURL, err)
	}

	pl, err := s.nd.FindPlaylist(startupCtx, cfg.playlistName)
	if err != nil {
		log.Fatalf("resolving playlist: %v", err)
	}
	s.playlistID = pl.ID
	log.Printf("target playlist %q resolved (id=%s, %d songs)", pl.Name, pl.ID, pl.SongCount)

	// An empty catalog means a first run: seed it from the playlist itself,
	// which already lists everything the library holds.
	if s.cat.Size() == 0 {
		if err := s.bootstrap(startupCtx); err != nil {
			log.Fatalf("bootstrap: %v", err)
		}
	} else {
		log.Printf("catalog loaded with %d tracks", s.cat.Size())
	}

	if n := s.cat.PendingCount(); n > 0 {
		log.Printf("%d download(s) still pending, the worker will keep looking for them", n)
	}

	s.checkMusicDir()
	s.resumeReceived()
	go s.runWorker(ctx)
	go s.runReconciler(ctx)
	go s.runWatcher(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("/add", s.handleAdd)
	mux.HandleFunc("/reindex", s.handleReindex)
	mux.HandleFunc("/status", s.handleStatus)
	mux.HandleFunc("/failed", s.handleFailed)
	mux.HandleFunc("/retry", s.handleRetry)
	mux.HandleFunc("/playlists", s.handlePlaylists)
	mux.HandleFunc("/metube/clear", s.handleMeTubeClear)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	httpServer := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("listening on %s", cfg.listenAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = httpServer.Shutdown(shutdownCtx)

	if err := s.cat.Save(); err != nil {
		log.Printf("saving catalog: %v", err)
	}
}

// waitForNavidrome blocks until Navidrome answers or the context runs out.
//
// On a machine that is powered down overnight, both containers start at once
// and this one frequently wins the race. Exiting on the first failed ping would
// hand the problem to Docker's restart backoff, which grows after each attempt
// and can leave the service down long after Navidrome is ready.
func (s *server) waitForNavidrome(ctx context.Context) error {
	const retryDelay = 10 * time.Second

	attempt := 0
	for {
		attempt++
		err := s.nd.Ping(ctx)
		if err == nil {
			if attempt > 1 {
				log.Printf("Navidrome answered on attempt %d", attempt)
			}
			return nil
		}

		select {
		case <-ctx.Done():
			return err
		case <-time.After(retryDelay):
			log.Printf("Navidrome not ready yet (%v), retrying", err)
		}
	}
}

// bootstrap fills an empty catalog from the target playlist. One API call
// replaces what would otherwise be a full filesystem scan.
func (s *server) bootstrap(ctx context.Context) error {
	log.Printf("catalog is empty, seeding from playlist %q", s.cfg.playlistName)

	pl, err := s.nd.GetPlaylist(ctx, s.playlistID)
	if err != nil {
		return err
	}

	tracks := make([]catalog.Track, 0, len(pl.Entry))
	for _, song := range pl.Entry {
		tracks = append(tracks, catalog.Track{
			SongID:   song.ID,
			Title:    song.Title,
			Artist:   song.Artist,
			Duration: song.Duration,
		})
	}
	s.cat.Replace(tracks)
	s.cat.LearnVideos(videosOf(pl.Entry))

	if err := s.cat.Save(); err != nil {
		return err
	}
	log.Printf("catalog seeded with %d tracks", len(tracks))
	return nil
}

// readParams collects request parameters from wherever the client chose to put
// them: the query string, a form body, or a JSON body.
//
// Shortcut apps differ in what they send, and a misplaced parameter produces a
// confusing "unauthorized" rather than a useful error. Accepting all three
// removes a whole category of setup problems.
func readParams(r *http.Request) map[string]string {
	out := make(map[string]string)
	for key, values := range r.URL.Query() {
		if len(values) > 0 {
			out[key] = values[0]
		}
	}

	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			for key, value := range body {
				if s, ok := value.(string); ok {
					out[key] = s
				}
			}
		}
		return out
	}

	// ParseForm only understands url-encoded bodies. Shortcut apps commonly
	// send multipart instead, which needs its own parser — without it every
	// field arrives empty and the request looks unauthenticated.
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		const maxMemory = 1 << 20 // 1 MB; these requests carry only short fields.
		_ = r.ParseMultipartForm(maxMemory)
	} else {
		_ = r.ParseForm()
	}

	for key, values := range r.PostForm {
		if len(values) > 0 {
			out[key] = values[0]
		}
	}
	return out
}

// authorize decides whether a request may proceed and, when it may not, writes
// the reply. It returns true only for a request that carries the shared token.
// An empty API_TOKEN leaves the service open, which is only appropriate on a
// trusted network.
//
// A client that keeps failing is locked out first, before its token is even
// looked at: checking the token of a locked-out client would let it keep
// guessing at no cost.
func (s *server) authorize(w http.ResponseWriter, r *http.Request, p map[string]string) bool {
	if s.cfg.apiToken == "" {
		return true
	}

	client := clientIP(r)
	if wait, blocked := s.guard.Blocked(client); blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		replyError(w, wantsJSON(p), http.StatusTooManyRequests, "too_many_attempts",
			"too many failed attempts, try again later")
		return false
	}

	if s.tokenOK(r, p) {
		s.guard.Reset(client)
		return true
	}

	// Say enough to diagnose a misconfigured shortcut without ever logging the
	// token itself.
	log.Printf("unauthorized: client=%s method=%s content-type=%q params=%v token_sent=%v auth_header=%v",
		client, r.Method, r.Header.Get("Content-Type"), keysOf(p),
		p["token"] != "", r.Header.Get("Authorization") != "")
	if s.guard.Fail(client) {
		log.Printf("locking out %s after repeated wrong tokens", client)
	}
	replyError(w, wantsJSON(p), http.StatusUnauthorized, "unauthorized", "unauthorized")
	return false
}

// tokenOK reports whether the request presents the shared token, either as a
// parameter or as a Bearer header. The header is the better choice for a
// public hostname: URLs end up in access logs, headers do not.
func (s *server) tokenOK(r *http.Request, p map[string]string) bool {
	if tokenMatches(strings.TrimSpace(p["token"]), s.cfg.apiToken) {
		return true
	}
	if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return tokenMatches(strings.TrimSpace(bearer), s.cfg.apiToken)
	}
	return false
}

// keysOf lists parameter names, so the log shows what arrived without showing
// any of the values.
func keysOf(p map[string]string) []string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// handleAdd is the endpoint the phone shortcut calls. It accepts the URL as a
// query parameter or a form field, and answers in plain text so the shortcut
// can show the result directly, or in JSON with format=json (see respond.go).
func (s *server) handleAdd(w http.ResponseWriter, r *http.Request) {
	p := readParams(r)
	if !s.authorize(w, r, p) {
		return
	}
	asJSON := wantsJSON(p)

	// Some shortcut apps send the link JSON-escaped, so the slashes arrive as
	// "\/". Undoing that keeps the logs readable and the matching predictable.
	rawURL := strings.ReplaceAll(strings.TrimSpace(p["url"]), `\/`, "/")
	if rawURL == "" {
		replyError(w, asJSON, http.StatusBadRequest, "missing_url", "missing url parameter")
		return
	}

	force := p["force"] == "1"
	targets, ok := s.wantedTarget(w, r, p, asJSON)
	if !ok {
		return
	}

	// Step one: the free check. A link already downloaded is answered here
	// without touching the network or spawning yt-dlp.
	// A link naming a playlist and no single video is a request for the whole
	// playlist. One shared while a playlist is merely open names both, and is
	// handled below as the single song it is.
	if _, isPlaylist := youtube.ExtractPlaylistID(rawURL); isPlaylist {
		s.addPlaylist(w, asJSON, rawURL, force, targets)
		return
	}

	videoID, ok := youtube.ExtractID(rawURL)
	if !ok {
		if strings.Contains(rawURL, "/@") {
			replyError(w, asJSON, http.StatusBadRequest, "channel_not_supported",
				"CHANNELS ARE NOT SUPPORTED\nSend a song or a playlist link.")
			return
		}
		replyError(w, asJSON, http.StatusBadRequest, "invalid_url",
			"could not read a YouTube video id from that link")
		return
	}
	if !force && s.answerKnown(w, r, asJSON, videoID, targets) {
		return
	}

	// Everything downstream uses the canonical URL rather than the link that
	// was shared. Share links carry tracking parameters and come in several
	// shapes; rebuilding from the id gives yt-dlp and MeTube exactly one form
	// to deal with.
	canonicalURL := "https://www.youtube.com/watch?v=" + videoID

	// Everything past this point is slow — yt-dlp alone can take most of a
	// minute on this hardware, longer than a phone will wait — so the request is
	// written down and acknowledged now, and the work continues in the
	// background. The outcome, good or bad, arrives as a notification and is
	// always visible in /status.
	//
	// Naming what was accepted is worth a moment, though: a sub-second oEmbed
	// lookup, bounded so that a slow answer costs nothing but the name.
	name, err := s.probe.Preview(r.Context(), canonicalURL)
	if err != nil {
		log.Printf("preview of %s failed (the reply will not name it): %v", videoID, err)
		name = "(reading metadata)"
	}

	job := s.cat.AddPending(catalog.Pending{
		VideoID: videoID,
		URL:     canonicalURL,
		Title:   name,
		State:   catalog.StateReceived,
		Force:   force,
		Targets: targets,
	})
	s.save()
	log.Printf("job %s received: %s (%s)", job.ID, name, videoID)

	go s.processAdd(job)

	replyQueued(w, asJSON, job, name, err == nil, s.notifier.Enabled())
}

// answerKnown answers a request for a song that is in the library or on its way,
// and takes it to the requested targets. It returns false when it is neither.
func (s *server) answerKnown(w http.ResponseWriter, r *http.Request, asJSON bool, videoID string, targets []catalog.Target) bool {
	have := func() bool {
		track, found := s.cat.FindByVideo(videoID)
		if !found {
			return false
		}
		msg := fmt.Sprintf("ALREADY HAVE IT\n%s - %s\n\n", track.Artist, track.Title)
		res := addResult{Result: "already_have", Track: &trackView{
			VideoID: track.VideoID, Title: track.Title,
			Artist: track.Artist, Duration: track.Duration,
		}}
		if len(targets) > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			settled := s.fileNow(ctx, track, targets)
			if settled[0].State == catalog.TargetPending {
				// Navidrome could not do it now, so the worker goes on with it.
				wait := toTarget(catalog.Pending{
					VideoID: videoID, URL: "https://www.youtube.com/watch?v=" + videoID,
					Title: track.Title, Artist: track.Artist, Duration: track.Duration,
				}, track, settled, "already in the library")
				job, busy := s.cat.Active(videoID)
				if busy {
					job, busy = s.cat.AddTargets(job, settled)
				}
				if !busy {
					job = s.cat.AddPending(wait)
				}
				s.save()
				v := viewJob(job)
				res.Job, res.Notify = &v, s.notifier.Enabled()
			}
			res.Target = viewTarget(settled, targets)
			msg += targetLines(settled) + "\n\n"
		}
		replyAdd(w, asJSON, http.StatusConflict, msg+"Add &force=1 to download anyway.", res)
		return true
	}
	if have() {
		return true
	}

	// A request for something already in flight is answered with that job.
	active, ok := s.cat.Active(videoID)
	if !ok {
		return false
	}
	if len(targets) > 0 {
		if active, ok = s.cat.AddTargets(active, targets); !ok {
			return have() // it ended this very moment
		}
		s.save()
	}
	v := viewJob(active)
	msg := fmt.Sprintf("ALREADY QUEUED\nJob %s is %s.\n", active.ID, active.State)
	if len(targets) > 0 {
		msg += targetLines(targets) + "\n"
	}
	replyAdd(w, asJSON, http.StatusOK, msg+"Check /status?job="+active.ID,
		addResult{Result: "already_queued", Job: &v, Target: viewTarget(active.Targets, targets), Notify: s.notifier.Enabled()})
	return true
}

// save persists the catalog, logging instead of failing: a disk hiccup must not
// take a request down with it.
func (s *server) save() {
	if err := s.cat.Save(); err != nil {
		log.Printf("saving catalog: %v", err)
	}
}

// handleReindex rebuilds the catalog from the playlist.
func (s *server) handleReindex(w http.ResponseWriter, r *http.Request) {
	p := readParams(r)
	if !s.authorize(w, r, p) {
		return
	}
	if err := s.bootstrap(r.Context()); err != nil {
		reply(w, http.StatusBadGateway, "reindex failed: "+err.Error())
		return
	}
	reply(w, http.StatusOK, fmt.Sprintf("reindexed: %d tracks", s.cat.Size()))
}

// handleStatus reports what the service currently knows: every active job with
// its state, and the most recent finished ones with the reason they ended.
//
// With ?job=<id> (a job id or a YouTube video id) it describes just that one.
// With format=json it answers the same as data (see respond.go).
func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	p := readParams(r)
	if !s.authorize(w, r, p) {
		return
	}
	asJSON := wantsJSON(p)

	if ref := strings.TrimSpace(p["job"]); ref != "" {
		job, ok := s.cat.LastJob(ref)
		if !ok {
			replyError(w, asJSON, http.StatusNotFound, "job_not_found", "no job with that id")
			return
		}
		detail := s.jobDetail(job)
		if asJSON {
			writeJSON(w, http.StatusOK, map[string]jobDetailView{"job": detail})
			return
		}
		var b strings.Builder
		writeJob(&b, job, true)
		writeDetail(&b, detail)
		reply(w, http.StatusOK, b.String())
		return
	}

	if asJSON {
		writeJSON(w, http.StatusOK, statusResult{
			Playlist: playlistView{ID: s.playlistID, Name: s.cfg.playlistName},
			Indexed:  s.cat.Size(),
			Active:   viewJobs(s.cat.Pending()),
			Recent:   viewJobs(s.cat.History(20)),
			Version:  version,
			Features: features,
		})
		return
	}

	var b strings.Builder
	fmt.Fprintf(&b, "playlist: %s (%s)\n", s.cfg.playlistName, s.playlistID)
	fmt.Fprintf(&b, "indexed:  %d tracks\n", s.cat.Size())

	active := s.cat.Pending()
	fmt.Fprintf(&b, "\nIN PROGRESS: %d\n", len(active))
	for _, j := range active {
		writeJob(&b, j, false)
	}

	history := s.cat.History(20)
	fmt.Fprintf(&b, "\nRECENT (newest first):\n")
	for _, j := range history {
		writeJob(&b, j, false)
	}
	reply(w, http.StatusOK, b.String())
}

// writeJob prints one job. The long form adds everything known about it.
func writeJob(b *strings.Builder, j catalog.Pending, long bool) {
	name := strings.TrimSpace(j.Artist + " - " + j.Title)
	if j.Artist == "" {
		name = j.Title
	}
	fmt.Fprintf(b, "  [%s] %-10s %s\n", j.ID, j.State, name)
	if j.Reason != "" {
		fmt.Fprintf(b, "      why: %s\n", j.Reason)
	}
	if j.State == catalog.StateRetrying {
		fmt.Fprintf(b, "      next try: %s (retry %d)\n", j.NextTry.Format(time.RFC3339), j.Retries)
	}
	for _, t := range j.Targets {
		fmt.Fprintf(b, "      also for: %s (%s)", t.Name, t.State)
		if t.Reason != "" {
			fmt.Fprintf(b, ": %s", t.Reason)
		}
		b.WriteByte('\n')
	}
	if long {
		fmt.Fprintf(b, "      video:    %s\n", j.VideoID)
		if j.Filename != "" {
			fmt.Fprintf(b, "      file:     %s\n", j.Filename)
		}
		fmt.Fprintf(b, "      checks:   %d\n", j.Attempts)
		fmt.Fprintf(b, "      created:  %s\n", j.Created.Format(time.RFC3339))
		fmt.Fprintf(b, "      updated:  %s\n", j.Updated.Format(time.RFC3339))
	}
}

// runWorker files finished downloads into the playlist.
//
// It wakes on a timer but does nothing at all when no downloads are pending,
// so an idle service costs no CPU and makes no requests.
func (s *server) runWorker(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.workerInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.cat.PendingCount() == 0 {
				continue
			}
			if err := s.filePending(ctx); err != nil {
				log.Printf("worker: %v", err)
			}
		}
	}
}

// displayName is how a job is named in messages.
func displayName(j catalog.Pending) string {
	if j.Artist == "" {
		return j.Title
	}
	return j.Artist + " - " + j.Title
}

// findByFile returns the library song whose file is the one MeTube wrote.
func findByFile(songs []navidrome.Song, filename string) (string, bool) {
	want := catalog.FileKey(filename)
	if want == "" {
		return "", false
	}
	for _, song := range songs {
		if catalog.FileKey(song.Path) == want {
			return song.ID, true
		}
	}
	return "", false
}

func reply(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintln(w, msg)
}

func formatDuration(seconds int) string {
	if seconds <= 0 {
		return "?"
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

// runReconciler periodically makes the playlist match the library.
//
// The worker only files what this service itself queued and managed to
// recognise in Navidrome. Anything else — a song whose tags differ from what
// yt-dlp reported, one dropped into the music folder by hand, one filed while
// the service was down — never reached the playlist, and nothing noticed. This
// pass does not depend on recognising anything: it asks Navidrome for every
// song and the playlist for its contents, and adds the difference.
//
// RECONCILE_INTERVAL=0 turns it off, for anyone who prunes the playlist on
// purpose and does not want songs put back.
func (s *server) runReconciler(ctx context.Context) {
	if s.cfg.reconcileEvery <= 0 {
		log.Println("reconcile: disabled (RECONCILE_INTERVAL=0)")
		return
	}

	run := func() {
		if err := s.reconcile(ctx); err != nil {
			log.Printf("reconcile: %v", err)
		}
	}

	// Shortly after boot, once Navidrome has had a moment to settle.
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
		run()
	}

	ticker := time.NewTicker(s.cfg.reconcileEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// reconcile adds to the playlist every library song it is missing, and teaches
// the duplicate index about songs it had never seen.
func (s *server) reconcile(ctx context.Context) error {
	s.playlistMu.Lock()
	defer s.playlistMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	// A scan in progress means the library is still changing underneath us.
	if scanning, err := s.nd.Scanning(ctx); err != nil {
		return fmt.Errorf("checking scan status: %w", err)
	} else if scanning {
		return nil
	}

	songs, err := s.nd.AllSongs(ctx, 500)
	if err != nil {
		return fmt.Errorf("listing library: %w", err)
	}
	pl, err := s.nd.GetPlaylist(ctx, s.playlistID)
	if err != nil {
		return fmt.Errorf("reading playlist: %w", err)
	}

	// An empty answer from a healthy-looking server would make every song look
	// missing from nothing, or the playlist look empty and trigger a mass add.
	if len(songs) == 0 {
		return errors.New("Navidrome returned an empty library, not touching the playlist")
	}

	missing := missingFromPlaylist(songs, pl.Entry)

	// Keep the duplicate index complete too: a song that never went through the
	// worker is otherwise invisible to the duplicate check.
	known := s.cat.SongIDs()
	learned := 0
	for _, song := range songs {
		if _, ok := known[song.ID]; ok {
			continue
		}
		s.cat.Add(catalog.Track{
			SongID:   song.ID,
			Title:    song.Title,
			Artist:   song.Artist,
			Duration: song.Duration,
		})
		learned++
	}

	if n := s.cat.LearnVideos(videosOf(songs)); n > 0 {
		log.Printf("reconcile: learned the video of %d song(s)", n)
	}

	if len(missing) > 0 {
		ids := make([]string, 0, len(missing))
		for _, song := range missing {
			ids = append(ids, song.ID)
		}
		// In chunks, so one huge request cannot time out and leave it half done.
		const chunk = 100
		for start := 0; start < len(ids); start += chunk {
			end := min(start+chunk, len(ids))
			if err := s.nd.AddToPlaylist(ctx, s.playlistID, ids[start:end]); err != nil {
				s.save()
				return fmt.Errorf("adding to playlist: %w", err)
			}
		}
		log.Printf("reconcile: added %d song(s) that were in the library but not in %s",
			len(missing), s.cfg.playlistName)

		var b strings.Builder
		fmt.Fprintf(&b, "%d song(s) were in your library but not in %s, so I added them:\n",
			len(missing), s.cfg.playlistName)
		for i, song := range missing {
			if i == 8 {
				fmt.Fprintf(&b, "...and %d more", len(missing)-8)
				break
			}
			fmt.Fprintf(&b, "- %s - %s\n", song.Artist, song.Title)
		}
		s.notifier.Send(ctx, "Playlist repaired", strings.TrimSpace(b.String()),
			notify.PriorityDefault, "wrench")
	}
	if learned > 0 {
		log.Printf("reconcile: indexed %d song(s) the duplicate check had not seen", learned)
	}

	s.save()
	return nil
}

// videosOf maps song ids to the YouTube video each one was downloaded from, for
// the songs whose comment is that link.
func videosOf(songs []navidrome.Song) map[string]string {
	out := make(map[string]string, len(songs))
	for _, song := range songs {
		if id, ok := youtube.LinkID(song.Comment); ok {
			out[song.ID] = id
		}
	}
	return out
}

// missingFromPlaylist returns the songs of the library that are not in the
// playlist, each at most once and in library order.
func missingFromPlaylist(library, playlist []navidrome.Song) []navidrome.Song {
	in := make(map[string]struct{}, len(playlist))
	for _, p := range playlist {
		in[p.ID] = struct{}{}
	}
	var out []navidrome.Song
	for _, song := range library {
		if _, ok := in[song.ID]; ok {
			continue
		}
		in[song.ID] = struct{}{} // a song repeated in the library is added once
		out = append(out, song)
	}
	return out
}
