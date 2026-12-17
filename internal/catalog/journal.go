package catalog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Stage names the part of the journey a job was in, so a failure says where it
// happened and not only why.
type Stage string

const (
	// StageRequest: accepted, or skipped, before any backend was involved.
	StageRequest Stage = "request"
	// StageMetadata: reading title and duration from YouTube.
	StageMetadata Stage = "metadata"
	// StageHandoff: asking MeTube to download it.
	StageHandoff Stage = "metube_handoff"
	// StageDownload: MeTube downloading it.
	StageDownload Stage = "metube_download"
	// StageLibrary: waiting for Navidrome to index the file.
	StageLibrary Stage = "navidrome"
	// StagePlaylist: adding it to the target playlist.
	StagePlaylist Stage = "playlist"
)

// Event is one step in the life of a job. Events are only ever appended, so the
// full story of a song stays readable after the job itself leaves the history.
type Event struct {
	Time    time.Time `json:"time"`
	Job     string    `json:"job"`
	VideoID string    `json:"videoId"`
	Title   string    `json:"title,omitempty"`
	Artist  string    `json:"artist,omitempty"`
	Seconds int       `json:"duration,omitempty"`
	Force   bool      `json:"force,omitempty"`
	URL     string    `json:"url,omitempty"`
	State   JobState  `json:"state"`
	Stage   Stage     `json:"stage,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	File    string    `json:"file,omitempty"`
	// Batch is the id of the playlist job this song was requested with.
	Batch     string `json:"batch,omitempty"`
	BatchName string `json:"batchName,omitempty"`
	Album     *Album `json:"album,omitempty"`
	Playlist  string `json:"playlist,omitempty"`
	Source    string `json:"source,omitempty"`
	Folder    string `json:"folder,omitempty"`
	// Targets are the extra playlists, with their outcome at this point.
	Targets []Target `json:"targets,omitempty"`
}

// journal is the append-only event log, one JSON object per line.
//
// It is a file of its own, rather than part of the catalog, because the catalog
// is rewritten whole on every save. Appending costs the same however long the
// history grows, and a power cut can damage the last line at most.
type journal struct {
	mu   sync.Mutex
	path string
}

// journalPath places the log next to the catalog: /data/catalog.json keeps its
// events in /data/catalog.events.jsonl.
func journalPath(catalogPath string) string {
	return strings.TrimSuffix(catalogPath, filepath.Ext(catalogPath)) + ".events.jsonl"
}

// append writes events and forces them to disk before returning. A failure is
// logged instead of returned: losing a line of history must not lose the song.
func (j *journal) append(events ...Event) {
	if len(events) == 0 {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.write(events); err != nil {
		log.Printf("writing job history: %v", err)
	}
}

func (j *journal) write(events []Event) error {
	if err := os.MkdirAll(filepath.Dir(j.path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(j.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	var buf bytes.Buffer
	// A line cut short by a power loss must not swallow the next one.
	if info, err := f.Stat(); err == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, info.Size()-1); err == nil && last[0] != '\n' {
			buf.WriteByte('\n')
		}
	}
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, e := range events {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		return err
	}
	return f.Sync()
}

// scan reads every event in order. Unreadable lines are skipped: one damaged
// record must not hide all the others.
//
// It takes no lock: the file only ever grows, and a line still being written is
// skipped like a damaged one. Reading a long history never holds up the service.
func (j *journal) scan(fn func(Event)) error {
	f, err := os.Open(j.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var e Event
			if json.Unmarshal(line, &e) == nil {
				fn(e)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// eventOf describes the current state of a job as an event.
func eventOf(p *Pending) Event {
	return Event{
		Time: p.Updated, Job: p.ID, VideoID: p.VideoID, Title: p.Title, Artist: p.Artist,
		State: p.State, Stage: p.Stage, Detail: p.Reason, File: p.Filename,
		Seconds: p.Duration, Force: p.Force, URL: p.URL, Playlist: p.Playlist,
		Batch: p.Batch, BatchName: p.BatchName, Source: p.Source, Folder: p.Folder,
		Targets: p.Targets, Album: p.Album,
	}
}

// jobOf rebuilds the last known form of a job from its latest event.
func jobOf(e Event) Pending {
	return Pending{
		ID: e.Job, VideoID: e.VideoID, Title: e.Title, Artist: e.Artist,
		State: e.State, Stage: e.Stage, Reason: e.Detail, Filename: e.File,
		Duration: e.Seconds, Force: e.Force, URL: e.URL, Playlist: e.Playlist,
		Batch: e.Batch, BatchName: e.BatchName, Source: e.Source, Folder: e.Folder, Created: e.Time, Updated: e.Time,
		Targets: e.Targets, Album: e.Album,
	}
}

// Events returns every recorded step of one job, oldest first.
func (c *Catalog) Events(jobID string) ([]Event, error) {
	var out []Event
	err := c.journal.scan(func(e Event) {
		if e.Job == jobID {
			out = append(out, e)
		}
	})
	return out, err
}

// BatchJobs returns the current form of every song requested with a playlist,
// in the order they were requested. A song retried by hand counts once, with its
// latest outcome.
func (c *Catalog) BatchJobs(batchID string) ([]Pending, error) {
	songs, err := c.fold(func(e Event) bool { return e.Batch == batchID }, func(e Event) string { return e.VideoID })
	if err != nil {
		return nil, err
	}
	// The log leaves out what only matters while a job is active, such as when
	// its next retry is due.
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i, song := range songs {
		if p, ok := c.pending[song.VideoID]; ok && p.ID == song.ID {
			songs[i] = *p
		}
	}
	return songs, nil
}

// Unresolved lists the songs whose most recent request failed and that are
// neither in the library index nor being retried, newest first.
//
// A song that arrived some other way counts as present, by the same rule that
// would skip it if it were requested again. One requested with force=1 does not:
// there the library having it was no reason to stop.
func (c *Catalog) Unresolved() ([]Pending, error) {
	failed, err := c.failedRequests()
	if err != nil {
		return nil, err
	}
	out := make([]Pending, 0, len(failed))
	for _, p := range failed {
		if !p.Force && p.Playlist == "" {
			if _, have := c.FindDuplicate(p.Artist, p.Title, p.Duration); have {
				continue
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// failedRequests is Unresolved judging by the video id alone.
func (c *Catalog) failedRequests() ([]Pending, error) {
	last, err := c.fold(func(Event) bool { return true }, func(e Event) string { return e.VideoID })
	if err != nil {
		return nil, err
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	// Failures recorded before the event log existed live only in the history.
	seen := make(map[string]bool, len(last))
	for _, p := range last {
		seen[p.VideoID] = true
	}
	for i := len(c.history) - 1; i >= 0; i-- {
		if p := c.history[i]; !seen[p.VideoID] {
			seen[p.VideoID] = true
			last = append(last, *p)
		}
	}

	out := make([]Pending, 0)
	for _, p := range last {
		if p.State != StateFailed {
			continue
		}
		if _, active := c.pending[p.VideoID]; active {
			continue
		}
		if _, have := c.byVideo[p.VideoID]; have {
			continue
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out, nil
}

// fold reduces the log to the latest form of each distinct key.
func (c *Catalog) fold(keep func(Event) bool, key func(Event) string) ([]Pending, error) {
	index := make(map[string]int)
	var out []Pending
	err := c.journal.scan(func(e Event) {
		if !keep(e) {
			return
		}
		job := jobOf(e)
		k := key(e)
		if i, ok := index[k]; ok {
			if out[i].ID == job.ID {
				job.Created = out[i].Created
			}
			out[i] = job
			return
		}
		index[k] = len(out)
		out = append(out, job)
	})
	return out, err
}

// LastJob finds the most recent job for a job id or YouTube id anywhere in the
// record: active, recently finished, or only in the event log.
func (c *Catalog) LastJob(ref string) (Pending, bool) {
	if ref == "" {
		return Pending{}, false
	}
	if p, ok := c.FindJob(ref); ok {
		return p, true
	}
	var found Pending
	ok := false
	if err := c.journal.scan(func(e Event) {
		if e.Job == ref || e.VideoID == ref {
			created := e.Time
			if ok && found.ID == e.Job {
				created = found.Created
			}
			found, ok = jobOf(e), true
			found.Created = created
		}
	}); err != nil {
		log.Printf("reading job history: %v", err)
	}
	return found, ok
}
