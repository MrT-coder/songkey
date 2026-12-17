package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/navidrome"
)

var gym = []catalog.Target{{ID: "gym", Name: "Gym", State: catalog.TargetPending}}

func withGym(t *testing.T) *world {
	w := newWorld(t)
	w.others = map[string][]navidrome.Song{"gym": {{ID: "old"}}}
	return w
}

func (w *world) inGym() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return songIDsOf(w.others["gym"])
}

func (w *world) inMain() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return songIDsOf(w.playlist)
}

func songIDsOf(songs []navidrome.Song) string {
	var out []string
	for _, s := range songs {
		out = append(out, s.ID)
	}
	return strings.Join(out, " ")
}

// arrives puts a requested song with a target on disk and in the library.
func (w *world) arrives(videoID, title, songID string) catalog.Pending {
	job := queued(videoID, title)
	job.Targets = gym
	job = w.cat.AddPending(job)
	w.finish(videoID, title+".mp3")
	w.library = append(w.library, navidrome.Song{ID: songID, Title: title, Artist: "Band", Path: title + ".mp3"})
	return job
}

func target(t *testing.T, job catalog.Pending) catalog.Target {
	t.Helper()
	if len(job.Targets) != 1 {
		t.Fatalf("targets = %+v, want one", job.Targets)
	}
	return job.Targets[0]
}

func add(w *world, query string) (int, map[string]any) {
	w.t.Helper()
	rec := do(w.server, w.handleAdd, "/add?format=json&"+query)
	return rec.Code, decode(w.t, rec)
}

func TestSongGoesIntoTheMainPlaylistAndItsTarget(t *testing.T) {
	w := withGym(t)
	w.arrives("vid00000001", "One", "s1")
	w.arrives("vid00000002", "Two", "old") // already in the target
	w.pass()
	if w.inMain() != "s1 old" || w.inGym() != "old s1" {
		t.Fatalf("main = %q, gym = %q", w.inMain(), w.inGym())
	}
	for id, want := range map[string]catalog.TargetState{"vid00000001": catalog.TargetAdded, "vid00000002": catalog.TargetPresent} {
		if j := w.job(id); j.State != catalog.StateFiled || target(t, j).State != want {
			t.Errorf("%s = %+v, want filed and %s", id, j, want)
		}
	}
}

func TestTargetThatFailsForNowIsTriedAgainWithoutRepeatingTheSong(t *testing.T) {
	w := withGym(t)
	w.arrives("vid00000001", "One", "s1")
	w.othersFail = map[string]any{"code": 0, "message": "database is locked"}
	w.pass()
	j := w.job("vid00000001")
	if j.State != catalog.StateDownloaded || !strings.Contains(j.Reason, "Gym") || !strings.Contains(j.Reason, "locked") {
		t.Fatalf("job = %+v, want it waiting for its target", j)
	}
	if w.inMain() != "s1" {
		t.Fatalf("main = %q, the song must be there whatever happens to the target", w.inMain())
	}

	// The server loses power; the catalog on disk is all that is left.
	reloadCatalog(t, w)
	w.othersFail = nil
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateFiled || j.Reason != "" || target(t, j).State != catalog.TargetAdded {
		t.Fatalf("job = %+v, want it filed", j)
	}
	if w.inMain() != "s1" || w.inGym() != "old s1" || len(w.added) != 0 {
		t.Fatalf("main = %q, gym = %q, downloads = %d", w.inMain(), w.inGym(), len(w.added))
	}
}

func TestTargetFailureIsReportedAndTheSongKept(t *testing.T) {
	for name, c := range map[string]struct{ code, passes int }{
		"refused": {50, 1}, "deleted": {70, 1}, "keeps failing": {0, targetTries},
	} {
		t.Run(name, func(t *testing.T) {
			w := withGym(t)
			w.arrives("vid00000001", "One", "s1")
			w.othersFail = map[string]any{"code": c.code, "message": "no way"}
			for i := 1; i <= c.passes; i++ {
				if j := w.job("vid00000001"); j.State == catalog.StateFiled {
					t.Fatalf("gave up before pass %d", i)
				}
				w.pass()
			}
			j := w.job("vid00000001")
			if tg := target(t, j); j.State != catalog.StateFiled || tg.State != catalog.TargetFailed || !strings.Contains(tg.Reason, "no way") {
				t.Fatalf("job = %+v", j)
			}
			if !w.toldAbout("not added", "Band - One", "Gym", "no way") {
				t.Errorf("nobody was told: %q", w.told)
			}
		})
	}
}

func TestSongInTheLibraryIsAddedToTheTargetWithoutDownloading(t *testing.T) {
	w := withGym(t)
	w.library = []navidrome.Song{{ID: "s1", Title: "One"}}
	w.cat.Add(catalog.Track{VideoID: "vid00000001", SongID: "s1", Title: "One", Artist: "Band"})
	w.cat.Add(catalog.Track{VideoID: "vid00000002", SongID: "gone", Title: "Two", Artist: "Band"})

	for _, c := range []struct{ video, state, reason string }{
		{"vid00000001", "added", ""},
		{"vid00000001", "already_there", ""},
		{"vid00000002", "failed", "no longer in the library"},
	} {
		status, body := add(w, "target=gym&url="+url(c.video))
		tg, _ := body["target"].(map[string]any)
		if status != http.StatusConflict || body["result"] != "already_have" || tg["state"] != c.state || tg["name"] != "Gym" {
			t.Fatalf("%s: %d %v, want already_have and %s", c.video, status, body, c.state)
		}
		if reason, _ := tg["reason"].(string); !strings.Contains(reason, c.reason) {
			t.Errorf("reason = %q, want %q", reason, c.reason)
		}
	}
	if w.inGym() != "old s1" || len(w.added) != 0 {
		t.Fatalf("gym = %q, downloads = %d", w.inGym(), len(w.added))
	}
	if _, body := add(w, "url="+url("vid00000001")); body["target"] != nil || body["result"] != "already_have" {
		t.Errorf("without a target: %v", body)
	}
}

func TestSameSongUnderAnotherLinkStillReachesTheTarget(t *testing.T) {
	w := withGym(t)
	w.library = []navidrome.Song{{ID: "s1"}}
	w.cat.Add(catalog.Track{VideoID: "vid00000001", SongID: "s1", Title: "One", Artist: "Band", Duration: 100})
	w.listing(`{"id":"vid00000009","title":"One","uploader":"Band","duration":100}`, "")
	job := w.cat.AddPending(catalog.Pending{VideoID: "vid00000009", URL: url("vid00000009"), State: catalog.StateReceived, Targets: gym})
	w.down = true // answering must not wait for Navidrome
	w.processAdd(job)
	w.down = false
	if !w.toldAbout("Skipped", "It will also go into Gym") {
		t.Errorf("told = %q", w.told)
	}
	w.pass()
	if j := w.job("vid00000009"); j.State != catalog.StateDuplicate || target(t, j).State != catalog.TargetAdded {
		t.Fatalf("job = %+v", j)
	}
	if w.inGym() != "old s1" || w.inMain() != "" || len(w.added) != 0 {
		t.Fatalf("gym = %q, main = %q, downloads = %d", w.inGym(), w.inMain(), len(w.added))
	}
}

func TestTargetJoinsASongAlreadyOnItsWay(t *testing.T) {
	w := withGym(t)
	w.cat.AddPending(queued("vid00000001", "One"))
	status, body := add(w, "target=gym&url="+url("vid00000001"))
	if tg, _ := body["target"].(map[string]any); status != http.StatusOK || body["result"] != "already_queued" || tg["state"] != "pending" {
		t.Fatalf("%d %v", status, body)
	}
	w.finish("vid00000001", "One.mp3")
	w.library = []navidrome.Song{{ID: "s1", Title: "One", Path: "One.mp3"}}
	w.pass()
	if w.inGym() != "old s1" || w.job("vid00000001").State != catalog.StateFiled {
		t.Fatalf("gym = %q, job = %+v", w.inGym(), w.job("vid00000001"))
	}
}

func TestPlaylistPassesItsTargetToEverySong(t *testing.T) {
	w := withGym(t)
	w.listing(album, "")
	w.library = []navidrome.Song{{ID: "s1", Title: "One"}}
	w.cat.Add(catalog.Track{VideoID: "vid00000001", SongID: "s1", Title: "One", Artist: "Band", Duration: 100})
	w.cat.AddPending(queued("vid00000002", "Two")) // asked for on its own, without a target

	status, body := add(w, "target=gym&url=https://www.youtube.com/playlist?list=PL1")
	if tg, _ := body["target"].(map[string]any); status != http.StatusAccepted || tg["state"] != "pending" {
		t.Fatalf("%d %v", status, body)
	}
	id := body["job"].(map[string]any)["id"].(string)
	w.until("the downloads", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.added) == 1 })
	w.until("the hand-off", func() bool { return w.job("vid00000003").State == catalog.StateQueued })
	if j := w.job("vid00000001"); j.SongID != "s1" || j.Batch != id {
		t.Fatalf("the song the library has = %+v, want a job for its target", j)
	}

	w.mu.Lock()
	for i, name := range []string{"Two", "Three"} {
		w.finish(fmt.Sprintf("vid0000000%d", i+2), name+".mp3")
		w.library = append(w.library, navidrome.Song{ID: fmt.Sprintf("s%d", i+2), Title: name, Path: name + ".mp3"})
	}
	w.mu.Unlock()
	w.pass()
	if w.inGym() != "old s2 s1 s3" || w.inMain() != "s2 s3" {
		t.Fatalf("gym = %q, main = %q", w.inGym(), w.inMain())
	}
	if !w.toldAbout("Complete: Album", "1 of 3 songs added", "2 already had") {
		t.Errorf("summary missing: %q", w.told)
	}

	detail := decode(t, do(w.server, w.handleStatus, "/status?format=json&job="+id))["job"].(map[string]any)
	songs := detail["songs"].([]any)
	if detail["state"] != "expanded" || detail["targets"] != nil || len(songs) != 3 {
		t.Fatalf("detail = %v", detail)
	}
	for _, song := range songs {
		song := song.(map[string]any)
		got := fmt.Sprint(song["targets"])
		want := "state:added"
		if song["video_id"] == "vid00000002" {
			want = "<nil>" // its own job, asked for earlier, takes it there
		}
		if !strings.Contains(got, want) {
			t.Errorf("%v: targets %s, want %s", song["video_id"], got, want)
		}
	}
}

func TestRetryByHandKeepsTheTarget(t *testing.T) {
	w := withGym(t)
	w.cfg.retryDelays = nil
	job := queued("vid00000001", "One")
	job.Targets = gym
	job = w.cat.AddPending(job)
	w.breaks("vid00000001", "HTTP Error 403")
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateFailed {
		t.Fatalf("job = %+v", j)
	}
	// Push it out of the recent history, so only the event log knows it.
	for i := 0; i < 400; i++ {
		v := fmt.Sprintf("x%010d", i)
		w.cat.AddPending(catalog.Pending{VideoID: v})
		w.cat.Finish(v, catalog.StateDuplicate, "")
	}
	if _, recent := w.cat.FindJob(job.ID); recent {
		t.Fatal("the job is still in the recent history")
	}
	do(w.server, w.handleRetry, "/retry?job="+job.ID)
	if tg := target(t, w.job("vid00000001")); tg.ID != "gym" || tg.State != catalog.TargetPending {
		t.Fatalf("target = %+v", tg)
	}
	w.until("the retry", func() bool { return w.job("vid00000001").State == catalog.StateQueued })
}

func TestUnusableTargetsAreRefusedBeforeAnythingStarts(t *testing.T) {
	w := withGym(t)
	link := "&url=" + url("vid00000001")
	for id, want := range map[string]struct {
		status int
		code   string
	}{
		"nope":   {http.StatusNotFound, "target_not_found"},
		"smart":  {http.StatusForbidden, "target_not_writable"},
		"theirs": {http.StatusForbidden, "target_not_writable"},
	} {
		status, body := add(w, "target="+id+link)
		if status != want.status || errorCode(t, body) != want.code {
			t.Errorf("%s: %d %v", id, status, body)
		}
	}
	w.down = true
	if status, body := add(w, "target=gym"+link); status != http.StatusBadGateway || errorCode(t, body) != "target_unavailable" {
		t.Errorf("Navidrome down: %d %v", status, body)
	}
	if n := w.cat.PendingCount(); n != 0 {
		t.Errorf("%d jobs were started", n)
	}
}

func TestMainPlaylistAsTargetAsksForNothingExtra(t *testing.T) {
	w := withGym(t)
	w.cat.AddPending(queued("vid00000001", "One"))
	if _, body := add(w, "target=pl-1&url="+url("vid00000001")); body["target"] != nil || len(w.job("vid00000001").Targets) != 0 {
		t.Fatalf("%v", body)
	}
}

func TestPlaylistsListsOnlyWhatCanBeATarget(t *testing.T) {
	w := withGym(t)
	list := decode(t, do(w.server, w.handlePlaylists, "/playlists?format=json"))["playlists"].([]any)
	got := fmt.Sprint(list)
	want := "[map[default:true id:pl-1 name:songkey song_count:2] map[default:false id:gym name:Gym song_count:1]]"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	w.cfg.apiToken = "secret"
	if rec := do(w.server, w.handlePlaylists, "/playlists"); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d", rec.Code)
	}
}

func reloadCatalog(t *testing.T, w *world) {
	t.Helper()
	if err := w.cat.Save(); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Load(w.cfg.dataPath)
	if err != nil {
		t.Fatal(err)
	}
	w.cat = cat
}

func TestNavidromeTroubleOnlyDelaysASongInTheLibrary(t *testing.T) {
	w := withGym(t)
	w.library = []navidrome.Song{{ID: "s1", Title: "One"}}
	w.cat.Add(catalog.Track{VideoID: "vid00000001", SongID: "s1", Title: "One", Artist: "Band"})
	link := "url=" + url("vid00000001")

	w.othersFail = map[string]any{"code": 0, "message": "database is locked"}
	status, body := add(w, "target=gym&"+link)
	tg, _ := body["target"].(map[string]any)
	if status != http.StatusConflict || body["result"] != "already_have" || tg["state"] != "pending" || body["job"] == nil {
		t.Fatalf("%d %v, want it still on its way", status, body)
	}

	reloadCatalog(t, w)
	w.othersFail, w.down = nil, true
	_ = w.filePending(context.Background()) // Navidrome is gone altogether
	w.down = false
	w.pass()
	j := w.job("vid00000001")
	if j.State != catalog.StateDuplicate || target(t, j).State != catalog.TargetAdded || w.inGym() != "old s1" {
		t.Fatalf("job = %+v, gym = %q", j, w.inGym())
	}
	if w.cat.Size() != 1 || w.inMain() != "" || len(w.added) != 0 {
		t.Errorf("tracks = %d, main = %q, downloads = %d; the rest must not change", w.cat.Size(), w.inMain(), len(w.added))
	}
}

func TestSongInTheLibraryThatNeverReachesItsTargetIsReported(t *testing.T) {
	for name, gone := range map[string]bool{"refused": false, "song deleted": true} {
		t.Run(name, func(t *testing.T) {
			w := withGym(t)
			if !gone {
				w.library = []navidrome.Song{{ID: "s1", Title: "One"}}
			}
			w.othersFail = map[string]any{"code": 0, "message": "database is locked"}
			w.cat.AddPending(toTarget(catalog.Pending{VideoID: "vid00000001", Title: "One", Artist: "Band"},
				catalog.Track{SongID: "s1"}, gym, "already in the library"))
			for i := 0; i < targetTries; i++ {
				w.pass()
			}
			j := w.job("vid00000001")
			if j.State != catalog.StateDuplicate || target(t, j).State != catalog.TargetFailed || !w.toldAbout("not added", "One", "Gym") {
				t.Fatalf("job = %+v, told = %q", j, w.told)
			}
		})
	}
}

// Every request for a playlist waits while one is expanded, so that must not
// depend on Navidrome answering.
func TestExpandingAPlaylistDoesNotWaitForNavidrome(t *testing.T) {
	w := withGym(t)
	w.down = true
	w.listing(album, "")
	w.cat.Add(catalog.Track{VideoID: "vid00000001", SongID: "s1", Title: "One", Artist: "Band", Duration: 100})
	job := w.request()
	w.cat.AddTargets(job, gym)
	w.processPlaylist(job)
	if j := w.job(job.ID); j.State != catalog.StateExpanded {
		t.Fatalf("job = %+v", j)
	}
	if n := w.cat.BatchActive(job.ID); n != 3 {
		t.Errorf("%d songs on their way, want all 3", n)
	}
}
