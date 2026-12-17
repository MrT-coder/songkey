package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/metube"
	"github.com/MrT-coder/songkey/internal/navidrome"
	"github.com/MrT-coder/songkey/internal/notify"
	"github.com/MrT-coder/songkey/internal/youtube"
)

// world is a server wired to fake MeTube, Navidrome, ntfy and yt-dlp.
type world struct {
	*server
	t *testing.T

	mu       sync.Mutex
	reject   string           // MeTube refuses /add with this message
	added    []map[string]any // bodies MeTube accepted
	done     []map[string]any
	queue    []map[string]any
	library  []navidrome.Song
	playlist []navidrome.Song
	addFails bool     // Navidrome refuses to change the playlist
	told     []string // notifications, "title\nbody"

	others     map[string][]navidrome.Song // playlists besides the main one
	othersFail map[string]any              // the error Navidrome answers when they change
	down       bool                        // Navidrome does not answer
	stuck      bool                        // MeTube says ok but clears nothing
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/add", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if w.reject != "" {
			_ = json.NewEncoder(rw).Encode(map[string]string{"status": "error", "msg": w.reject})
			return
		}
		w.added = append(w.added, body)
		fmt.Fprint(rw, `{"status":"ok"}`)
	})
	mux.HandleFunc("/history", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		_ = json.NewEncoder(rw).Encode(map[string]any{"done": w.done, "queue": w.queue, "pending": []any{}})
	})
	mux.HandleFunc("/delete", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		var body struct {
			IDs         []string `json:"ids"`
			Where       string   `json:"where"`
			DeleteFiles *bool    `json:"delete_files"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Where != "done" || body.DeleteFiles == nil || *body.DeleteFiles {
			http.Error(rw, "this would cancel downloads or delete files", http.StatusBadRequest)
			return
		}
		for _, id := range body.IDs { // MeTube keys its list by URL
			for i, e := range w.done {
				if e["url"] == id && !w.stuck {
					w.done = append(w.done[:i:i], w.done[i+1:]...)
					break
				}
			}
		}
		fmt.Fprint(rw, `{"status":"ok"}`)
	})
	mux.HandleFunc("/ntfy", func(_ http.ResponseWriter, r *http.Request) {
		body := make([]byte, 4096)
		n, _ := r.Body.Read(body)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.told = append(w.told, r.Header.Get("Title")+"\n"+string(body[:n]))
	})
	mux.HandleFunc("/rest/", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		res := map[string]any{"status": "ok"}
		if w.down {
			http.Error(rw, "down", http.StatusServiceUnavailable)
			return
		}
		if id := r.URL.Query().Get("id") + r.URL.Query().Get("playlistId"); w.others[id] != nil {
			switch {
			case strings.HasSuffix(r.URL.Path, "getPlaylist"):
				res["playlist"] = map[string]any{"id": id, "entry": w.others[id]}
			case w.othersFail != nil:
				res["error"] = w.othersFail
			default:
				for _, song := range r.URL.Query()["songIdToAdd"] {
					w.others[id] = append(w.others[id], navidrome.Song{ID: song})
				}
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"subsonic-response": res})
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/rest/") {
		case "getPlaylist":
			res["playlist"] = map[string]any{"id": "pl-1", "entry": w.playlist}
		case "getPlaylists":
			res["playlists"] = map[string]any{"playlist": []map[string]any{
				{"id": "pl-1", "name": "songkey", "songCount": 2, "owner": "u"},
				{"id": "gym", "name": "Gym", "songCount": 1, "owner": "U"},
				{"id": "smart", "name": "Smart", "owner": "u", "readonly": true},
				{"id": "theirs", "name": "Theirs", "owner": "other"},
			}}
		case "getSong":
			res["error"] = map[string]any{"code": 70, "message": "data not found"}
			for _, song := range w.library {
				if song.ID == r.URL.Query().Get("id") {
					delete(res, "error")
				}
			}
		case "search3":
			res["searchResult3"] = map[string]any{"song": w.library}
		case "updatePlaylist":
			if w.addFails {
				res["error"] = map[string]any{"code": 0, "message": "database is locked"}
				break
			}
			for _, id := range r.URL.Query()["songIdToAdd"] {
				w.playlist = append(w.playlist, navidrome.Song{ID: id})
			}
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"subsonic-response": res})
	})
	backend := httptest.NewServer(mux)
	t.Cleanup(backend.Close)

	w.server = jsonServer(t, "")
	w.cfg.retryDelays = []time.Duration{10 * time.Minute, time.Hour}
	w.cfg.maxPlaylistItems = 100
	w.nd = navidrome.New(backend.URL, "u", "p", 5*time.Second)
	w.mt = metube.New(backend.URL, "best", "mp3", "", 5*time.Second)
	w.notifier = notify.New(backend.URL + "/ntfy")
	w.probeSem = make(chan struct{}, 1)
	return w
}

func url(videoID string) string { return "https://www.youtube.com/watch?v=" + videoID }

func (w *world) pass() {
	w.t.Helper()
	if err := w.filePending(context.Background()); err != nil {
		w.t.Fatalf("filePending: %v", err)
	}
}

func (w *world) finish(videoID, file string) {
	w.done = append(w.done, map[string]any{"url": url(videoID), "status": "finished", "filename": file,
		"timestamp": time.Now().UnixNano()})
}

func (w *world) breaks(videoID, msg string) {
	w.done = append(w.done, map[string]any{"url": url(videoID), "status": "error", "msg": msg, "title": "T " + videoID,
		"format": "mp3", "timestamp": time.Now().UnixNano()})
}

func (w *world) job(ref string) catalog.Pending {
	w.t.Helper()
	j, ok := w.cat.LastJob(ref)
	if !ok {
		w.t.Fatalf("no job %q", ref)
	}
	return j
}

// due brings the scheduled retry of a job to now.
func (w *world) due(videoID string) {
	w.cat.Update(w.job(videoID), func(p *catalog.Pending) { p.NextTry = time.Now().Add(-time.Second) })
}

// until waits for work that continues in a goroutine.
func (w *world) until(what string, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	w.t.Fatalf("timed out waiting for %s", what)
}

func (w *world) toldAbout(parts ...string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, n := range w.told {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(n, p)
		}
		if all {
			return true
		}
	}
	return false
}

func queued(videoID, title string) catalog.Pending {
	return catalog.Pending{VideoID: videoID, URL: url(videoID), Title: title, Artist: "Band",
		State: catalog.StateQueued, Stage: catalog.StageDownload, Submitted: time.Now()}
}

func TestFailedDownloadIsRetriedAndThenFiled(t *testing.T) {
	w := newWorld(t)
	w.cat.AddPending(queued("vid00000001", "Song"))
	w.breaks("vid00000001", "Error solving 2 challenge requests")

	before := time.Now()
	w.pass()
	j := w.job("vid00000001")
	if j.State != catalog.StateRetrying || j.Stage != catalog.StageDownload || !strings.Contains(j.Reason, "challenge") {
		t.Fatalf("job = %+v, want it waiting for a retry with its error", j)
	}
	if wait := j.NextTry.Sub(before); wait < 9*time.Minute || wait > 11*time.Minute {
		t.Errorf("first retry in %s, want 10m", wait)
	}
	if !w.toldAbout("will retry", "Band - Song") {
		t.Errorf("no notice of the retry: %q", w.told)
	}

	w.pass() // not due yet
	if len(w.added) != 0 {
		t.Fatal("retried before its time")
	}

	w.due("vid00000001")
	w.pass()
	w.until("the retry", func() bool { return w.job("vid00000001").State == catalog.StateQueued })
	if len(w.added) != 1 || w.added[0]["url"] != url("vid00000001") {
		t.Fatalf("MeTube received %v", w.added)
	}

	w.done = nil
	w.finish("vid00000001", "Band - Song.mp3")
	w.library = []navidrome.Song{{ID: "s1", Title: "Band - Song", Path: "x/Band - Song.mp3"}}
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateFiled || j.Reason != "" {
		t.Fatalf("job = %+v, want filed", j)
	}
	if len(w.playlist) != 1 || w.playlist[0].ID != "s1" {
		t.Fatalf("playlist = %v", w.playlist)
	}
}

func TestRetriesRunOutIntoAFailureWithItsCause(t *testing.T) {
	w := newWorld(t)
	w.cfg.retryDelays = []time.Duration{time.Minute}
	w.cat.AddPending(queued("vid00000001", "Song"))
	w.reject = "HTTP Error 403: Forbidden"
	w.breaks("vid00000001", "HTTP Error 403: Forbidden")
	w.pass()
	w.due("vid00000001")
	w.pass()
	w.until("the failure", func() bool { return w.job("vid00000001").State == catalog.StateFailed })

	j := w.job("vid00000001")
	for _, want := range []string{"403", "gave up after 1 retries", "update the MeTube image"} {
		if !strings.Contains(j.Reason, want) {
			t.Errorf("reason %q lacks %q", j.Reason, want)
		}
	}
	if j.Stage != catalog.StageHandoff {
		t.Errorf("stage = %q, want the one that broke last", j.Stage)
	}
	w.until("the notification", func() bool { return w.toldAbout("Failed: Band - Song", "metube_handoff") })
}

func TestFinalErrorsAreNotRetried(t *testing.T) {
	w := newWorld(t)
	w.cat.AddPending(queued("vid00000001", "Song"))
	w.breaks("vid00000001", "Private video. Sign in if you've been granted access")
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateFailed || j.Retries != 0 {
		t.Fatalf("job = %+v, want failed at once", j)
	}
}

func TestDownloadLostByMeTubeIsDetected(t *testing.T) {
	w := newWorld(t)
	w.cat.AddPending(queued("vid00000001", "Song")) // and MeTube knows nothing of it
	for i := 0; i < lostAfter; i++ {
		if j := w.job("vid00000001"); j.State != catalog.StateQueued {
			t.Fatalf("after %d passes: %+v", i, j)
		}
		w.pass()
	}
	j := w.job("vid00000001")
	if j.State != catalog.StateRetrying || !strings.Contains(j.Reason, "lost its queue") {
		t.Fatalf("job = %+v, want it recognised as lost", j)
	}
}

// What MeTube says it wrote must be what Navidrome has. A library song that only
// resembles the title proves nothing.
func TestSimilarSongIsNotProofOfArrival(t *testing.T) {
	w := newWorld(t)
	job := queued("vid00000001", "Perfecta")
	job.Artist, job.Duration = "Los Tres Amigos", 200
	w.cat.AddPending(job)
	w.finish("vid00000001", "Los Tres Amigos - Perfecta.mp3")
	w.library = []navidrome.Song{{ID: "other", Artist: "Los Tres Amigos", Title: "Imperfecta", Duration: 200, Path: "a/Imperfecta.mp3"}}
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateDownloaded {
		t.Fatalf("job = %+v, want it still waiting for its file", j)
	}
	if len(w.playlist) != 0 {
		t.Fatalf("playlist = %v, want nothing added", w.playlist)
	}
}

func TestSongAlreadyInThePlaylistIsNotAddedTwice(t *testing.T) {
	w := newWorld(t)
	w.cat.AddPending(queued("vid00000001", "Song"))
	w.finish("vid00000001", "Song.mp3")
	w.library = []navidrome.Song{{ID: "s1", Title: "Song", Path: "Song.mp3"}}
	w.playlist = []navidrome.Song{{ID: "s1"}} // the reconciler got there first
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateFiled || len(w.playlist) != 1 {
		t.Fatalf("job = %+v, playlist = %v", j, w.playlist)
	}
}

func TestPlaylistFailureKeepsTheJobAlive(t *testing.T) {
	w := newWorld(t)
	w.cat.AddPending(queued("vid00000001", "Song"))
	w.finish("vid00000001", "Song.mp3")
	w.library = []navidrome.Song{{ID: "s1", Title: "Song", Path: "Song.mp3"}}
	w.addFails = true
	if err := w.filePending(context.Background()); err == nil {
		t.Fatal("no error although Navidrome refused")
	}
	if j := w.job("vid00000001"); j.State != catalog.StateDownloaded || !strings.Contains(j.Reason, "database is locked") {
		t.Fatalf("job = %+v", j)
	}
	w.addFails = false
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateFiled || len(w.playlist) != 1 {
		t.Fatalf("job = %+v, playlist = %v", j, w.playlist)
	}
}

// listing makes the fake yt-dlp answer with a playlist, or fail with stderr.
func (w *world) listing(body, stderr string) {
	dir := w.t.TempDir()
	script := "#!/bin/sh\ncat '" + dir + "/out'\n"
	if stderr != "" {
		script = "#!/bin/sh\necho '" + stderr + "' >&2\nexit 1\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(body), 0o644); err != nil {
		w.t.Fatal(err)
	}
	bin := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.probe = youtube.NewProber(bin, 5*time.Second)
}

const album = `{"title":"Album","entries":[
 {"id":"vid00000001","title":"One","uploader":"Band","duration":100},
 {"id":"vid00000002","title":"Two","uploader":"Band","duration":200},
 {"id":"vid00000003","title":"Three","uploader":"Band","duration":300},
 {"id":"","title":"[Deleted video]"}]}`

func (w *world) request() catalog.Pending {
	return w.cat.AddPending(catalog.Pending{VideoID: playlistKey("PL1"), Playlist: "PL1",
		URL: "https://www.youtube.com/playlist?list=PL1", State: catalog.StateReceived})
}

func TestAlbumReportsWhatArrivedAndWhatDidNot(t *testing.T) {
	w := newWorld(t)
	w.cfg.retryDelays = nil
	w.cat.Add(catalog.Track{VideoID: "old", Title: "Two", Artist: "Band", Duration: 200})
	w.listing(album, "")
	req := w.request()
	w.processPlaylist(req)

	if j := w.job(req.ID); j.State != catalog.StateExpanded || !strings.Contains(j.Reason, "downloading: 2") ||
		!strings.Contains(j.Reason, "unavailable on YouTube: 1") {
		t.Fatalf("playlist job = %+v", j)
	}
	if j := w.job("vid00000002"); j.State != catalog.StateDuplicate || !strings.Contains(j.Reason, "probable duplicate of Band - Two") {
		t.Fatalf("skipped song = %+v, want it recorded with its reason", j)
	}

	w.finish("vid00000001", "One.mp3")
	w.library = []navidrome.Song{{ID: "s1", Title: "One", Path: "One.mp3"}}
	w.pass()
	if w.toldAbout("Incomplete") || w.toldAbout("Complete") {
		t.Fatal("album reported while a song was still pending")
	}
	w.breaks("vid00000003", "boom")
	w.pass()
	if !w.toldAbout("Incomplete: Album", "1 of 3 songs added, 1 already had", "missing: Band - Three", "boom") {
		t.Fatalf("notifications = %q", w.told)
	}

	body := decode(t, do(w.server, w.handleStatus, "/status?format=json&job="+req.ID))
	songs, _ := body["job"].(map[string]any)["songs"].([]any)
	got := map[string]string{}
	for _, s := range songs {
		m := s.(map[string]any)
		got[m["title"].(string)] = m["state"].(string)
	}
	if len(got) != 3 || got["One"] != "filed" || got["Two"] != "duplicate" || got["Three"] != "failed" {
		t.Errorf("songs = %v", got)
	}
}

func TestPlaylistCutShortIsResumed(t *testing.T) {
	w := newWorld(t)
	w.listing(album, "")
	req := w.request()
	// The machine went down after the first song was written down.
	w.cat.AddPending(catalog.Pending{VideoID: "vid00000001", URL: url("vid00000001"), Title: "One", Artist: "Band",
		Duration: 100, State: catalog.StateReceived, Batch: req.ID})

	w.resumeReceived()
	w.until("all three songs in MeTube", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.added) == 3
	})
	w.until("the playlist job to end", func() bool { return w.job(req.ID).State == catalog.StateExpanded })
	songs, err := w.cat.BatchJobs(req.ID)
	if err != nil || len(songs) != 3 {
		t.Fatalf("songs = %+v, %v", songs, err)
	}
}

func TestUnreadablePlaylistIsRecordedAndRetried(t *testing.T) {
	w := newWorld(t)
	w.listing("", "ERROR: unable to download API page")
	req := w.request()
	w.processPlaylist(req)
	j := w.job(req.ID)
	if j.State != catalog.StateRetrying || j.Stage != catalog.StageMetadata || !strings.Contains(j.Reason, "unable to download API page") {
		t.Fatalf("job = %+v", j)
	}
	if body := do(w.server, w.handleStatus, "/status").Body.String(); !strings.Contains(body, "unable to download API page") {
		t.Errorf("/status does not show it:\n%s", body)
	}
}

func TestDownloadsStartedInMeTubeAreAdopted(t *testing.T) {
	w := newWorld(t)
	w.cat.Add(catalog.Track{VideoID: "vid00000004", Title: "Have it"})
	w.breaks("vid00000001", "boom")
	w.breaks("vid00000002", "boom")
	w.done[1]["format"] = "mp4" // a film, not music
	w.finish("vid00000003", "Done.mp3")
	w.breaks("vid00000004", "boom")
	w.done[0]["folder"] = "UTOPIA"

	if err := w.adoptFromMeTube(context.Background()); err != nil {
		t.Fatal(err)
	}
	active := w.cat.Pending()
	if len(active) != 1 || active[0].VideoID != "vid00000001" || active[0].Source != catalog.SourceMeTube {
		t.Fatalf("active = %+v, want only the failed song", active)
	}

	w.pass()
	w.due("vid00000001")
	w.pass()
	w.until("the retry", func() bool { return w.job("vid00000001").State == catalog.StateQueued })
	if w.added[0]["folder"] != "UTOPIA" {
		t.Errorf("retried into folder %v, want the original", w.added[0]["folder"])
	}

	// Once it has failed for good, MeTube's leftover entry must not revive it.
	w.cat.Finish("vid00000001", catalog.StateFailed, "boom")
	if err := w.adoptFromMeTube(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := w.cat.PendingCount(); n != 0 {
		t.Errorf("%d job(s) revived", n)
	}
}

func TestFailedAndRetryEndpoints(t *testing.T) {
	w := newWorld(t)
	job := w.cat.AddPending(queued("vid00000001", "Song"))
	w.cat.Update(job, func(p *catalog.Pending) { p.Stage = catalog.StageDownload })
	w.cat.Finish("vid00000001", catalog.StateFailed, "MeTube: boom")

	text := do(w.server, w.handleFailed, "/failed").Body.String()
	for _, want := range []string{"FAILED: 1", job.ID, "Band - Song", "why: MeTube: boom", "where: metube_download"} {
		if !strings.Contains(text, want) {
			t.Errorf("/failed lacks %q:\n%s", want, text)
		}
	}
	list, _ := decode(t, do(w.server, w.handleFailed, "/failed?format=json"))["failed"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != job.ID {
		t.Fatalf("failed = %v", list)
	}

	r := do(w.server, w.handleRetry, "/retry?format=json&job="+job.ID)
	if r.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", r.Code, r.Body)
	}
	w.until("the retry", func() bool { return w.job("vid00000001").State == catalog.StateQueued })
	if got := decode(t, do(w.server, w.handleFailed, "/failed?format=json"))["failed"].([]any); len(got) != 0 {
		t.Errorf("still listed as failed: %v", got)
	}

	for target, want := range map[string]struct {
		status int
		code   string
	}{
		"/retry?format=json&job=nope":        {http.StatusNotFound, "job_not_found"},
		"/retry?format=json":                 {http.StatusNotFound, "job_not_found"},
		"/retry?format=json&job=vid00000001": {http.StatusConflict, "not_retryable"}, // queued
		"/retry?format=json&job=" + job.ID:   {http.StatusConflict, "not_retryable"}, // superseded
	} {
		r := do(w.server, w.handleRetry, target)
		if code := errorCode(t, decode(t, r)); r.Code != want.status || code != want.code {
			t.Errorf("%s = %d %s, want %d %s", target, r.Code, code, want.status, want.code)
		}
	}
}

func TestNewEndpointsNeedTheToken(t *testing.T) {
	s := jsonServer(t, "secret")
	for name, h := range map[string]http.HandlerFunc{"failed": s.handleFailed, "retry": s.handleRetry} {
		if r := do(s, h, "/"+name+"?all=1"); r.Code != http.StatusUnauthorized {
			t.Errorf("/%s without token: %d, want 401", name, r.Code)
		}
	}
}

func TestStatusOfAJobTellsItsStory(t *testing.T) {
	w := newWorld(t)
	w.cat.AddPending(queued("vid00000001", "Song"))
	w.breaks("vid00000001", "boom")
	w.pass()
	text := do(w.server, w.handleStatus, "/status?job=vid00000001").Body.String()
	for _, want := range []string{"HISTORY", "queued", "retrying", "metube_download: MeTube: boom", "next try:"} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}
}

// The wait before a new download must not be cut short by MeTube's old claim that
// it finished.
func TestRetryAfterAMissingFileDownloadsAgain(t *testing.T) {
	w := newWorld(t)
	job := w.cat.AddPending(queued("vid00000001", "Song"))
	w.finish("vid00000001", "Song.mp3")
	w.pass()
	w.cat.Update(job, func(p *catalog.Pending) { p.Attempts = maxPendingAttempts })
	w.pass()
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateRetrying || j.Stage != catalog.StageLibrary {
		t.Fatalf("job = %+v, want it waiting for its retry", j)
	}
	w.due("vid00000001")
	w.pass()
	w.until("a new download", func() bool { return w.job("vid00000001").State == catalog.StateQueued })
	if len(w.added) != 1 {
		t.Fatalf("MeTube received %v", w.added)
	}
}

func TestForcedDownloadIsNotSatisfiedByTheOldCopy(t *testing.T) {
	old := navidrome.Song{ID: "old", Artist: "Band", Title: "Song", Duration: 200, Path: "Band/Song.mp3"}
	setup := func(t *testing.T) (*world, catalog.Pending) {
		w := newWorld(t)
		w.cat.Add(catalog.Track{SongID: "old", VideoID: "vid00000001", Artist: "Band", Title: "Song", Duration: 200})
		w.library = []navidrome.Song{old}
		job := queued("vid00000001", "Song")
		job.Duration, job.Force = 200, true
		return w, job
	}

	t.Run("MeTube wrote another file", func(t *testing.T) {
		w, job := setup(t)
		w.cat.AddPending(job)
		w.finish("vid00000001", "Song (new rip).mp3")
		w.pass()
		if j := w.job("vid00000001"); j.State != catalog.StateDownloaded {
			t.Fatalf("job = %+v, want it waiting for the new file", j)
		}
		w.library = append(w.library, navidrome.Song{ID: "new", Path: "Song (new rip).mp3"})
		w.pass()
		if j := w.job("vid00000001"); j.State != catalog.StateFiled || w.playlist[0].ID != "new" {
			t.Fatalf("job = %+v, playlist = %v", j, w.playlist)
		}
	})
	t.Run("never handed to MeTube", func(t *testing.T) {
		w, job := setup(t)
		job.State, job.Stage, job.Submitted = catalog.StateRetrying, catalog.StageMetadata, time.Time{}
		job.NextTry = time.Now().Add(time.Hour)
		w.cat.AddPending(job)
		w.finish("vid00000001", "Song.mp3") // left over from the first download
		w.pass()
		if j := w.job("vid00000001"); j.State != catalog.StateRetrying {
			t.Fatalf("job = %+v, want it still waiting for its retry", j)
		}
	})
}

func TestFilingAnOldRequestLeavesTheNewOneAlone(t *testing.T) {
	w := newWorld(t)
	old := w.cat.AddPending(queued("vid00000001", "Song"))
	fresh := w.cat.AddPending(queued("vid00000001", "Song"))
	if err := w.file(context.Background(), []catalog.Pending{old}, map[string]string{"vid00000001": "s1"}); err != nil {
		t.Fatal(err)
	}
	if j, ok := w.cat.Active("vid00000001"); !ok || j.ID != fresh.ID || j.State != catalog.StateQueued {
		t.Fatalf("new request = %+v, %v; want it untouched", j, ok)
	}
}

func TestRetryWithoutAJobStartsNothing(t *testing.T) {
	w := newWorld(t)
	path := filepath.Join(t.TempDir(), "catalog.json")
	// Records from before jobs had ids.
	old := `{"tracks":[],"pending":{},"history":[{"videoId":"vid00000001","title":"Song","state":"failed","reason":"x"}]}`
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	w.cat = cat
	if r := do(w.server, w.handleRetry, "/retry"); r.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404", r.Code)
	}
	if n := w.cat.PendingCount(); n != 0 {
		t.Errorf("%d job(s) started", n)
	}
}

func TestParseDelays(t *testing.T) {
	if d, err := parseDelays("10m, 1h,24h"); err != nil || len(d) != 3 || d[2] != 24*time.Hour {
		t.Errorf("got %v, %v", d, err)
	}
	if d, err := parseDelays("0"); err != nil || len(d) != 0 {
		t.Errorf("0 = %v, %v; want no retries", d, err)
	}
	for _, bad := range []string{"soon", "-5m", "10m,"} {
		if _, err := parseDelays(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The library can list a song under a tidier name than the one YouTube reports.
// Once reconciled, its link is still recognised and nothing is downloaded.
func TestReconcileRecognisesARenamedSongByItsLink(t *testing.T) {
	w := newWorld(t)
	const video = "ba_3_Dg_hCw"
	w.library = []navidrome.Song{{ID: "s1", Title: "Pero Ya No", Artist: "Bad Bunny", Duration: 160, Comment: url(video)}}
	w.cat.Replace([]catalog.Track{{SongID: "s1", Title: "Pero Ya No", Artist: "Bad Bunny", Duration: 160}})

	if _, ok := w.cat.FindByVideo(video); ok {
		t.Fatal("the video was already known")
	}
	if err := w.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, ok := w.cat.FindByVideo(video); !ok || got.SongID != "s1" {
		t.Errorf("after reconciling, the video is %+v, %v", got, ok)
	}
}
