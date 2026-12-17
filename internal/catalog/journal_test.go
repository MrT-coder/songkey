package catalog

import (
	"os"
	"testing"
	"time"
)

func states(events []Event) []JobState {
	out := make([]JobState, len(events))
	for i, e := range events {
		out[i] = e.State
	}
	return out
}

func same(a, b []JobState) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestEveryStepOfAJobIsRecorded(t *testing.T) {
	c, path := newTestCatalog(t)
	job := c.AddPending(Pending{VideoID: "vid1", Title: "Song", State: StateReceived})
	c.Update(job, func(p *Pending) { p.State, p.Stage = StateQueued, StageDownload })
	c.Update(job, func(p *Pending) { p.Attempts++ }) // not a step
	c.Update(job, func(p *Pending) { p.State, p.Reason = StateRetrying, "HTTP Error 403" })
	c.Update(job, func(p *Pending) { p.State, p.Reason = StateDownloaded, "" })
	c.ResolvePending(job, "song-1")

	// Read through a new catalog: the record must not depend on memory, nor on
	// the catalog having been saved.
	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	events, err := again.Events(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []JobState{StateReceived, StateQueued, StateRetrying, StateDownloaded, StateFiled}
	if !same(states(events), want) {
		t.Fatalf("states = %v, want %v", states(events), want)
	}
	if e := events[2]; e.Detail != "HTTP Error 403" || e.Stage != StageDownload || e.Time.IsZero() {
		t.Errorf("failure event = %+v, want its error, stage and time", e)
	}
}

func TestRecordOutlivesTheBoundedHistory(t *testing.T) {
	c, _ := newTestCatalog(t)
	first := c.AddPending(Pending{VideoID: "first", Title: "Lost"})
	c.Finish("first", StateFailed, "boom")
	for i := 0; i < maxHistory+1; i++ {
		c.AddPending(Pending{VideoID: "other"})
		c.Finish("other", StateDuplicate, "x")
	}
	if _, ok := c.FindJob("first"); ok {
		t.Fatal("setup: the job should have left the history")
	}
	for _, ref := range []string{first.ID, "first"} {
		if got, ok := c.LastJob(ref); !ok || got.ID != first.ID || got.Reason != "boom" || got.State != StateFailed {
			t.Errorf("LastJob(%q) = %+v, %v", ref, got, ok)
		}
	}
	failed, err := c.Unresolved()
	if err != nil || len(failed) != 1 || failed[0].ID != first.ID {
		t.Fatalf("Unresolved() = %+v, %v; want the old failure", failed, err)
	}
}

func TestUnresolvedForgetsWhatWasSolved(t *testing.T) {
	c, _ := newTestCatalog(t)
	for _, id := range []string{"filed", "active", "indexed", "lost"} {
		c.AddPending(Pending{VideoID: id, Title: id})
		c.Finish(id, StateFailed, "boom")
	}
	c.ResolvePending(c.AddPending(Pending{VideoID: "filed"}), "s1")
	c.AddPending(Pending{VideoID: "active"})
	c.Add(Track{VideoID: "indexed", Title: "indexed"})

	failed, err := c.Unresolved()
	if err != nil || len(failed) != 1 || failed[0].VideoID != "lost" {
		t.Fatalf("Unresolved() = %+v, %v; want only the lost song", failed, err)
	}
}

func TestUnresolvedIncludesFailuresFromBeforeTheRecord(t *testing.T) {
	c, path := newTestCatalog(t)
	c.AddPending(Pending{VideoID: "old", Title: "Old"})
	c.Finish("old", StateFailed, "boom")
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(journalPath(path)); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if failed, err := again.Unresolved(); err != nil || len(failed) != 1 || failed[0].VideoID != "old" {
		t.Fatalf("Unresolved() = %+v, %v", failed, err)
	}
}

func TestDamagedLineDoesNotHideTheRest(t *testing.T) {
	c, path := newTestCatalog(t)
	a := c.AddPending(Pending{VideoID: "a"})
	// What a power cut in the middle of a write leaves behind.
	f, err := os.OpenFile(journalPath(path), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"time":"2026-12-09T16:5`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	b := c.AddPending(Pending{VideoID: "b"})

	for _, job := range []Pending{a, b} {
		if events, err := c.Events(job.ID); err != nil || len(events) != 1 {
			t.Errorf("Events(%s) = %v, %v; want one", job.VideoID, events, err)
		}
	}
}

func TestReplacedRequestEndsWithAReason(t *testing.T) {
	c, _ := newTestCatalog(t)
	old := c.AddPending(Pending{VideoID: "v"})
	fresh := c.AddPending(Pending{VideoID: "v"})

	if got, ok := c.FindJob(old.ID); !ok || got.State != StateDuplicate || got.Reason != "replaced by a newer request, job "+fresh.ID {
		t.Fatalf("old job = %+v, %v", got, ok)
	}
	if c.Update(old, func(p *Pending) { p.State = StateFailed }) {
		t.Error("work on the old request changed the new one")
	}
	if got, _ := c.Active("v"); got.ID != fresh.ID || got.State != StateQueued {
		t.Errorf("active = %+v, want the new request untouched", got)
	}
}

func TestSkippedSongsAreRecordedWithoutCrowdingTheHistory(t *testing.T) {
	c, _ := newTestCatalog(t)
	c.AddPending(Pending{VideoID: "x", Batch: "pl1"})
	c.Log([]Pending{{VideoID: "y", Batch: "pl1", State: StateDuplicate, Reason: "already there"}})

	if len(c.History(10)) != 0 {
		t.Error("a skipped song entered the recent history")
	}
	songs, err := c.BatchJobs("pl1")
	if err != nil || len(songs) != 2 || songs[1].Reason != "already there" || songs[1].ID == "" {
		t.Fatalf("BatchJobs() = %+v, %v", songs, err)
	}
}

// The event log does not hold the retry schedule, so a song still in progress
// must be reported from its live job.
func TestBatchJobsReportTheRetryOfASongInProgress(t *testing.T) {
	c, _ := newTestCatalog(t)
	job := c.AddPending(Pending{VideoID: "x", Title: "Song", Batch: "pl1"})
	next := time.Now().Add(time.Hour)
	c.Update(job, func(p *Pending) { p.State, p.NextTry, p.Retries = StateRetrying, next, 2 })

	songs, err := c.BatchJobs("pl1")
	if err != nil || len(songs) != 1 {
		t.Fatalf("BatchJobs() = %+v, %v", songs, err)
	}
	if got := songs[0]; !got.NextTry.Equal(next) || got.Retries != 2 {
		t.Errorf("next try %v, retries %d; want %v and 2", got.NextTry, got.Retries, next)
	}
}

// A song can arrive some other way after its request failed: under another link,
// or copied into the folder by hand. The index then has it without this video id.
func TestUnresolvedLeavesOutSongsTheLibraryHas(t *testing.T) {
	c, _ := newTestCatalog(t)
	c.Add(Track{SongID: "s1", Title: "Cruzzi - Ja Morant", Artist: "Cruzzi", Duration: 180})
	fail := func(p Pending) {
		c.AddPending(p)
		c.Finish(p.VideoID, StateFailed, "boom")
	}
	fail(Pending{VideoID: "owned", Title: "Cruzzi - Ja Morant", Artist: "Cruzzi", Duration: 181})
	fail(Pending{VideoID: "missing", Title: "Another Song", Artist: "Cruzzi", Duration: 180})
	fail(Pending{VideoID: "longer", Title: "Cruzzi - Ja Morant", Artist: "Cruzzi", Duration: 400})
	fail(Pending{VideoID: "forced", Title: "Cruzzi - Ja Morant", Artist: "Cruzzi", Duration: 180, Force: true})
	fail(Pending{VideoID: "playlist:x", Playlist: "x", Title: "Cruzzi - Ja Morant"})

	list, err := c.Unresolved()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range list {
		got[p.VideoID] = true
	}
	if len(got) != 4 || got["owned"] {
		t.Errorf("unresolved = %v, want everything but the song the library has", got)
	}
}
