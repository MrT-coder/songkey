package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/metube"
	"github.com/MrT-coder/songkey/internal/navidrome"
	"github.com/MrT-coder/songkey/internal/notify"
	"github.com/MrT-coder/songkey/internal/youtube"
)

// A job moves through received -> queued -> downloaded -> filed. When a step
// breaks it goes to retrying, and from there back to the step that broke. Every
// change goes through the catalog, which writes it to the event log.

// lostAfter is how many worker passes a download may be unknown to both MeTube
// and the library before it counts as lost. MeTube forgets its queue when it is
// killed, and its history when someone clears it.
const lostAfter = 10

// clockSlack tolerates a MeTube host whose clock runs slightly behind.
const clockSlack = time.Minute

// playlistKey is the index key of the job of a playlist request, which has no
// video id of its own.
func playlistKey(playlistID string) string { return "playlist:" + playlistID }

// dispatch continues a received job from the step it had reached.
func (s *server) dispatch(job catalog.Pending) {
	switch {
	case job.Playlist != "":
		go s.processPlaylist(job)
	case needsMetadata(job):
		go s.processAdd(job)
	default:
		go s.handOff(job, 1)
	}
}

// needsMetadata reports whether a job still has to be identified and checked for
// duplicates. Playlist entries had that done from the listing, and downloads
// found in MeTube were the user's own choice.
func needsMetadata(job catalog.Pending) bool {
	if job.Batch != "" || job.Source != "" {
		return false
	}
	return job.Stage == "" || job.Stage == catalog.StageRequest || job.Stage == catalog.StageMetadata
}

// resumeReceived restarts jobs that were accepted but interrupted by a shutdown.
// The server is powered off every night, so this is a normal path, not an edge.
func (s *server) resumeReceived() {
	for _, p := range s.cat.Pending() {
		if p.State == catalog.StateReceived {
			log.Printf("job %s: resuming after restart (%s)", p.ID, p.VideoID)
			s.dispatch(p)
		}
	}
}

// processAdd carries a received job through metadata, duplicate check and
// hand-off to MeTube. It never returns an error: every outcome is written to
// the job, so nothing can vanish between the phone and MeTube.
func (s *server) processAdd(job catalog.Pending) {
	// One probe at a time. Several yt-dlp processes at once would exhaust this
	// machine's memory, and the shortcut no longer waits on the answer.
	s.probeSem <- struct{}{}
	ready := s.identify(&job)
	<-s.probeSem

	if ready {
		// MeTube is sometimes slow to answer right after boot, so a quick second
		// try is cheaper than waiting for the first scheduled retry.
		s.handOff(job, 3)
	}
}

// identify fills in the metadata of a job and checks it for duplicates. It
// reports whether the job should go on to MeTube.
func (s *server) identify(job *catalog.Pending) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Reached only for genuinely new links: this is the expensive check.
	meta, err := s.probe.Probe(ctx, job.URL)
	if err != nil {
		log.Printf("job %s: probe failed: %v", job.ID, err)
		s.retryAndTell(ctx, *job, catalog.StageMetadata, "could not read the video metadata: "+err.Error())
		return false
	}
	if meta.Degraded {
		log.Printf("job %s: yt-dlp failed, used the oEmbed fallback: no duration, "+
			"so the duplicate check matched on title alone", job.ID)
	}
	job.Title, job.Artist, job.Duration = meta.Title, meta.Artist, meta.Duration
	if !s.cat.Update(*job, func(p *catalog.Pending) {
		p.Title, p.Artist, p.Duration = meta.Title, meta.Artist, meta.Duration
	}) {
		return false // requested again meanwhile; the new job takes it from here
	}

	if !job.Force {
		if match, dup := s.cat.FindDuplicate(meta.Artist, meta.Title, meta.Duration); dup {
			reason := duplicateReason(match)
			note := ""
			done := catalog.Pending{ID: job.ID}
			s.cat.Update(*job, func(p *catalog.Pending) {
				if len(p.Targets) > 0 {
					*p = toTarget(*p, match.Track, p.Targets, reason)
					note = "\n" + targetLines(p.Targets)
				}
			})
			if note == "" {
				done, _ = s.cat.Finish(job.VideoID, catalog.StateDuplicate, reason)
			}
			log.Printf("job %s: %s", done.ID, reason)
			s.save()
			s.notifier.Send(ctx, "Skipped: "+displayName(*job),
				reason+note+"\n\nSend it again with force=1 to download anyway.\nJob "+done.ID,
				notify.PriorityDefault, "no_entry_sign")
			return false
		}
	}
	// From here on a restart or a retry resumes at the hand-off.
	s.cat.Update(*job, func(p *catalog.Pending) { p.Stage = catalog.StageHandoff })
	s.save()
	return true
}

func duplicateReason(m catalog.Match) string {
	return fmt.Sprintf("probable duplicate of %s - %s (%s)", m.Track.Artist, m.Track.Title, m.Reason)
}

// handOff asks MeTube to download a job, trying up to tries times in a row
// before leaving it to the scheduled retries.
func (s *server) handOff(job catalog.Pending, tries int) {
	if s.submit(job, tries) {
		return
	}
	s.tellBatch(job.Batch)
}

// submit does the hand-off and reports whether MeTube took the job.
func (s *server) submit(job catalog.Pending, tries int) bool {
	s.probeSem <- struct{}{}
	defer func() { <-s.probeSem }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Written down before asking, so whatever MeTube lists from now on is known
	// to be the answer to this request and not to an earlier one.
	if !s.cat.Update(job, func(p *catalog.Pending) {
		p.Submitted, p.Stage, p.Attempts, p.Filename = time.Now(), catalog.StageHandoff, 0, ""
	}) {
		return false
	}
	s.save()

	var err error
	for attempt := 1; ; attempt++ {
		if job.Folder != "" {
			err = s.mt.AddTo(ctx, job.URL, job.Folder)
		} else {
			err = s.mt.Add(ctx, job.URL)
		}
		if err == nil {
			break
		}
		log.Printf("job %s: metube rejected (attempt %d): %v", job.ID, attempt, err)
		if attempt >= tries {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	if err != nil {
		s.retryAndTell(ctx, job, catalog.StageHandoff, "MeTube rejected the download: "+err.Error())
		return false
	}

	s.cat.Update(job, func(p *catalog.Pending) {
		p.State, p.Stage, p.Reason = catalog.StateQueued, catalog.StageDownload, ""
	})
	s.save()
	log.Printf("job %s queued in MeTube: %s (%s)", job.ID, displayName(job), job.VideoID)
	return true
}

// permanentErrors are answers that no amount of retrying changes.
var permanentErrors = []string{
	"private video", "has been removed", "been terminated", "members-only", "copyright",
	"no readable songs",
}

func permanent(reason string) bool {
	reason = strings.ToLower(reason)
	for _, p := range permanentErrors {
		if strings.Contains(reason, p) {
			return true
		}
	}
	return false
}

// advice names the usual cause of an error whose text does not.
func advice(reason string) string {
	r := strings.ToLower(reason)
	for _, sign := range []string{"challenge", "403", "sign in to confirm", "needs to be reloaded"} {
		if strings.Contains(r, sign) {
			return " — YouTube refused yt-dlp; if it keeps happening, update the MeTube image"
		}
	}
	return ""
}

// retryOrFail schedules the next attempt of a job, or ends it as failed when the
// attempts are used up or the error is final.
func (s *server) retryOrFail(job catalog.Pending, stage catalog.Stage, reason string) (after catalog.Pending, retrying bool) {
	current, ok := s.cat.Active(job.VideoID)
	if !ok || current.ID != job.ID {
		return job, false // replaced or already finished: nothing left to decide
	}
	defer s.save()

	if !permanent(reason) && current.Retries < len(s.cfg.retryDelays) {
		next := time.Now().Add(s.cfg.retryDelays[current.Retries])
		s.cat.Update(job, func(p *catalog.Pending) {
			p.State, p.Stage, p.Reason = catalog.StateRetrying, stage, reason
			p.NextTry, p.Attempts, p.Filename, p.Tagged = next, 0, "", ""
			p.Retries++
			after = *p
		})
		log.Printf("job %s: failed at %s, retry %d at %s: %s", after.ID, stage, after.Retries,
			next.Format(time.RFC3339), reason)
		return after, true
	}

	if current.Retries > 0 {
		reason = fmt.Sprintf("%s (gave up after %d retries)", reason, current.Retries)
	}
	reason += advice(reason)
	s.cat.Update(job, func(p *catalog.Pending) { p.Stage = stage })
	after, _ = s.cat.Finish(job.VideoID, catalog.StateFailed, reason)
	log.Printf("job %s failed at %s: %s", after.ID, stage, reason)
	return after, false
}

// retryAndTell is retryOrFail for a single job, with its notification.
func (s *server) retryAndTell(ctx context.Context, job catalog.Pending, stage catalog.Stage, reason string) {
	after, retrying := s.retryOrFail(job, stage, reason)
	if after.Batch != "" {
		return // the playlist summary covers its songs
	}
	switch {
	case retrying && after.Retries == 1:
		s.tellRetrying(ctx, []catalog.Pending{after})
	case after.State == catalog.StateFailed:
		s.tellFailed(ctx, after)
	}
}

func (s *server) tellFailed(ctx context.Context, job catalog.Pending) {
	s.notifier.Send(ctx, "Failed: "+displayName(job),
		fmt.Sprintf("%s\nWhere: %s\nJob %s", job.Reason, job.Stage, job.ID), notify.PriorityHigh, "x")
}

// tellRetrying announces first failures, one message for all of them.
func (s *server) tellRetrying(ctx context.Context, jobs []catalog.Pending) {
	if len(jobs) == 0 {
		return
	}
	var b strings.Builder
	for i, j := range jobs {
		if i == 5 {
			fmt.Fprintf(&b, "...and %d more\n", len(jobs)-5)
			break
		}
		fmt.Fprintf(&b, "- %s: %s\n", displayName(j), shorten(j.Reason, 160))
	}
	fmt.Fprintf(&b, "Next try at %s. See /status.", jobs[0].NextTry.Format("15:04"))
	s.notifier.Send(ctx, fmt.Sprintf("%d download(s) failed, will retry", len(jobs)),
		b.String(), notify.PriorityDefault, "hourglass")
}

func shorten(text string, max int) string {
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > max {
		return string(r[:max]) + "..."
	}
	return text
}

// --- playlists ---------------------------------------------------------------

// addPlaylist accepts a playlist and hands the work to the background.
//
// Listing a playlist takes around a minute on modest hardware — longer than a
// phone shortcut will wait — so the request is answered immediately. It is a job
// like any other: if the machine goes down halfway, it is resumed.
func (s *server) addPlaylist(w http.ResponseWriter, asJSON bool, rawURL string, force bool, targets []catalog.Target) {
	msg := "PLAYLIST RECEIVED\n"
	var pl playlistView
	id, _ := youtube.ExtractPlaylistID(rawURL)
	pl.ID = id
	// The name is best effort: if YouTube does not answer in time the request is
	// accepted all the same, and the final notification names it.
	if name, err := s.probe.Preview(context.Background(), "https://www.youtube.com/playlist?list="+id); err == nil {
		pl.Name = name
		msg += name + "\n"
	} else {
		log.Printf("preview of playlist %s failed (the reply will not name it): %v", id, err)
	}
	msg += "Checking it against your library.\n\n"
	if len(targets) > 0 {
		msg += "Its songs will also go into " + targets[0].Name + ".\n"
	}
	if s.notifier.Enabled() {
		msg += "You will get a notification when the downloads are queued."
	} else {
		msg += "Check /status or the logs to see the result."
	}

	s.expandMu.Lock()
	defer s.expandMu.Unlock()
	job, busy := s.cat.Active(playlistKey(id))
	if busy && len(targets) > 0 {
		job, busy = s.cat.AddTargets(job, targets)
		s.save()
	}
	if !busy || job.State == catalog.StateRetrying {
		job = s.cat.AddPending(catalog.Pending{
			VideoID: playlistKey(id), Playlist: id, URL: rawURL,
			Title: pl.Name, State: catalog.StateReceived, Force: force, Targets: targets,
		})
		s.save()
		s.dispatch(job)
	}
	v := viewJob(job)
	replyAdd(w, asJSON, http.StatusAccepted, msg,
		addResult{Result: "playlist_received", Playlist: &pl, Job: &v, Target: viewTarget(targets, targets), Notify: s.notifier.Enabled()})
}

// processPlaylist queues every track of a playlist that is not already in the
// library.
//
// The expensive part is done once: a single flat listing yields the id, title
// and duration of every entry, and the duplicate check then runs entirely
// against the in-memory index. Every song is written down, as a job or as a
// skipped one with its reason, before the first is handed to MeTube: an album
// that arrives incomplete can always say which songs are missing and why.
func (s *server) processPlaylist(job catalog.Pending) {
	s.probeSem <- struct{}{}
	pl, err := s.probe.ProbePlaylist(context.Background(), job.URL, s.cfg.maxPlaylistItems)
	<-s.probeSem

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err == nil && len(pl.Entries) == 0 {
		err = fmt.Errorf("it has no readable songs (%d unavailable)", pl.Unavailable)
	}
	if err != nil {
		s.retryAndTell(ctx, job, catalog.StageMetadata, "could not read the playlist: "+err.Error())
		return
	}
	queued, summary, ok := s.expand(job, pl)
	if !ok {
		return // requested again meanwhile; the new job expands it
	}
	tags := "arrow_down"
	if len(queued) == 0 {
		tags = "white_check_mark"
	}
	s.notifier.Send(ctx, pl.Title, summary+"\nJob "+job.ID, notify.PriorityDefault, tags)
	for _, p := range queued {
		s.handOff(p, 1)
	}
}

// expand turns a playlist that was read into one job per song, and ends its own
// job. It returns the songs to download and a summary for a person.
//
// Requests for playlists wait for its lock, so nothing here may use the network.
func (s *server) expand(job catalog.Pending, pl youtube.Playlist) (queued []catalog.Pending, summary string, ok bool) {
	s.expandMu.Lock()
	defer s.expandMu.Unlock()

	album := albumOf(job, pl, s.cfg.maxPlaylistItems)
	var targets []catalog.Target
	if !s.cat.Update(job, func(p *catalog.Pending) {
		p.Title = pl.Title
		targets = p.Targets // may have grown since the request
	}) {
		return nil, "", false
	}
	log.Printf("playlist %q: %d entries, checking against %d indexed tracks",
		pl.Title, len(pl.Entries), s.cat.Size())

	var skipped []catalog.Pending
	had := 0
	for _, e := range pl.Entries {
		entry := catalog.Pending{
			VideoID: e.ID, URL: "https://www.youtube.com/watch?v=" + e.ID,
			Title: e.Title, Artist: e.Artist, Duration: e.Duration, Force: job.Force,
			State: catalog.StateReceived, Batch: job.ID, BatchName: pl.Title, Targets: targets,
		}
		if album != nil {
			own := *album
			own.Track = e.Index
			entry.Album = &own
		}
		active, busy := s.cat.Active(e.ID)
		if busy && active.Batch == job.ID {
			// Written down by an earlier run that was cut short, or listed twice.
			continue
		}
		if reason, track, other := s.skipReason(entry, active, busy); reason != "" {
			had++
			entry.State, entry.Stage, entry.Reason = catalog.StateDuplicate, catalog.StageRequest, reason
			if other != nil && len(targets) > 0 {
				// The job that is bringing the song takes it there as well.
				entry.Targets = nil
				if _, ok := s.cat.AddTargets(*other, targets); !ok {
					if t, found := s.cat.FindByVideo(other.VideoID); found { // it just ended
						track = &t
					}
				}
			}
			if track != nil && len(targets) > 0 {
				s.cat.AddPending(toTarget(entry, *track, targets, reason))
				continue
			}
			skipped = append(skipped, entry)
			continue
		}
		queued = append(queued, s.cat.AddPending(entry))
	}
	s.cat.Log(skipped)

	summary = fmt.Sprintf("%d songs found\ndownloading: %d\nalready had: %d",
		len(pl.Entries), len(queued), had)
	if pl.Unavailable > 0 {
		summary += fmt.Sprintf("\nunavailable on YouTube: %d", pl.Unavailable)
	}
	if len(pl.Entries) == s.cfg.maxPlaylistItems {
		summary += fmt.Sprintf("\n\nOnly the first %d entries were read.", s.cfg.maxPlaylistItems)
	}
	for _, t := range targets {
		summary += "\nalso going into: " + t.Name
	}
	// From here on the targets are the business of each song.
	s.cat.Update(job, func(p *catalog.Pending) { p.Targets = nil })
	s.cat.Finish(job.VideoID, catalog.StateExpanded, strings.Join(strings.Fields(summary), " "))
	s.save()
	log.Printf("playlist %q: queued %d, skipped %d", pl.Title, len(queued), had)
	return queued, summary, true
}

// skipReason says why a playlist entry needs no download, or "" when it does. It
// also returns what makes it unnecessary: the library song, or the job that is
// already bringing it.
func (s *server) skipReason(e, active catalog.Pending, busy bool) (string, *catalog.Track, *catalog.Pending) {
	if busy {
		return "already requested, job " + active.ID, nil, &active
	}
	if e.Force {
		return "", nil, nil
	}
	if t, found := s.cat.FindByVideo(e.VideoID); found {
		return fmt.Sprintf("already in the library: %s - %s", t.Artist, t.Title), &t, nil
	}
	if match, dup := s.cat.FindDuplicate(e.Artist, e.Title, e.Duration); dup {
		return duplicateReason(match), &match.Track, nil
	}
	if p, dup := s.cat.FindPendingDuplicate(e.Artist, e.Title, e.Duration); dup {
		return fmt.Sprintf("same song as %s, job %s", displayName(p), p.ID), nil, &p
	}
	return "", nil, nil
}

// tellBatch reports a playlist once none of its songs is waiting any more.
func (s *server) tellBatch(batchID string) {
	if batchID == "" || s.cat.BatchActive(batchID) > 0 {
		return
	}
	songs, err := s.cat.BatchJobs(batchID)
	if err != nil || len(songs) == 0 {
		log.Printf("summary of playlist job %s: %d songs, error %v", batchID, len(songs), err)
		return
	}

	var filed, had int
	var failed []catalog.Pending
	name := ""
	for _, p := range songs {
		name = p.BatchName
		switch p.State {
		case catalog.StateFiled:
			filed++
		case catalog.StateDuplicate:
			had++
		default:
			failed = append(failed, p)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d of %d songs added", filed, len(songs))
	if had > 0 {
		fmt.Fprintf(&b, ", %d already had or requested", had)
	}
	for i, p := range failed {
		if i == 5 {
			fmt.Fprintf(&b, "\n...and %d more (see /failed)", len(failed)-5)
			break
		}
		fmt.Fprintf(&b, "\n- missing: %s: %s", displayName(p), shorten(p.Reason, 160))
	}
	fmt.Fprintf(&b, "\nJob %s", batchID)

	s.batchMu.Lock()
	repeated := s.batchTold[batchID] == b.String()
	if s.batchTold == nil {
		s.batchTold = make(map[string]string)
	}
	s.batchTold[batchID] = b.String()
	s.batchMu.Unlock()
	if repeated {
		return
	}

	log.Printf("playlist %q settled: %d filed, %d already there, %d failed", name, filed, had, len(failed))
	title, priority, tags := "Complete: "+name, notify.PriorityDefault, "white_check_mark"
	if len(failed) > 0 {
		title, priority, tags = "Incomplete: "+name, notify.PriorityHigh, "warning"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s.notifier.Send(ctx, title, b.String(), priority, tags)
}

// --- worker ------------------------------------------------------------------

// filePending moves every active job forward with what MeTube and Navidrome say.
//
// MeTube answers "did the download work?" and Navidrome answers "is it in the
// library?". Asking only Navidrome — as this once did — cannot tell a failed
// download from a slow scan, so failures looked like songs that never arrived.
func (s *server) filePending(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	settled := make(map[string]bool) // playlists with a song that just ended
	defer func() {
		s.save()
		for batch := range settled {
			s.tellBatch(batch)
		}
	}()
	var retrying []catalog.Pending
	broke := func(p catalog.Pending, stage catalog.Stage, reason string) {
		after, again := s.retryOrFail(p, stage, reason)
		switch {
		case again && after.Retries == 1:
			retrying = append(retrying, after)
		case after.State == catalog.StateFailed && after.Batch != "":
			settled[after.Batch] = true
		case after.State == catalog.StateFailed:
			s.tellFailed(ctx, after)
		}
	}
	defer func() { s.tellRetrying(ctx, retrying) }()

	// One request covers every job. If MeTube is unreachable the pass still
	// continues with Navidrome alone; losing the failure signal for a minute is
	// better than losing the filing.
	history, histErr := s.mt.History(ctx)
	if histErr != nil {
		log.Printf("worker: %v", histErr)
	}

	var waiting []catalog.Pending // downloads that should be in the library
	for _, p := range s.cat.Pending() {
		if p.State == catalog.StateReceived {
			continue // a goroutine is working on it
		}
		if p.SongID != "" {
			waiting = append(waiting, p) // nothing to ask MeTube about
			continue
		}
		entry, known := metube.Entry{}, false
		// A job that never reached MeTube has no answer there; whatever it lists
		// belongs to an earlier request.
		asked := p.State != catalog.StateRetrying || p.Source != "" || !p.Submitted.IsZero()
		if histErr == nil && p.Playlist == "" && asked {
			since := time.Time{}
			if !p.Submitted.IsZero() {
				since = p.Submitted.Add(-clockSlack)
			}
			entry, known = history.FindSince(p.VideoID, since)
		}

		switch {
		case known && entry.Where == metube.InQueue:
			// Also covers a hand-off that timed out although MeTube took it.
			s.advance(p, catalog.StateQueued, catalog.StageDownload, "")
			continue
		case p.State == catalog.StateRetrying && p.Stage == catalog.StageLibrary:
			// MeTube says it finished, but the file never appeared. Only a new
			// download helps, so its old answer is ignored until the retry is due.
		case known && entry.Where == metube.Finished:
			p = s.advance(p, catalog.StateDownloaded, catalog.StageLibrary, entry.Filename)
		case known && p.State != catalog.StateRetrying:
			broke(p, catalog.StageDownload, "MeTube: "+entry.Message)
			continue
		}
		if p.State == catalog.StateRetrying {
			if !time.Now().Before(p.NextTry) {
				job := p
				if s.cat.Update(p, func(j *catalog.Pending) {
					j.State = catalog.StateReceived
					job = *j
				}) {
					log.Printf("job %s: retry %d", job.ID, job.Retries)
					s.dispatch(job)
				}
			}
			continue
		}
		waiting = append(waiting, p)
	}
	if len(waiting) == 0 {
		s.tellFiled(ctx, 0)
		return nil
	}

	// The library reads a file once, so its tags are settled before asking for it.
	library := s.libraryLister(ctx)
	waiting = s.tagDownloads(ctx, waiting, library)

	// A scan in progress means the results are not ready yet; wait it out
	// rather than piling another scan onto a slow machine.
	if scanning, err := s.nd.Scanning(ctx); err != nil {
		return fmt.Errorf("checking scan status: %w", err)
	} else if scanning {
		return nil
	}

	log.Printf("worker: looking for %d pending download(s)", len(waiting))
	found := make(map[string]string)
	var arrived []catalog.Pending
	for _, p := range waiting {
		if p.SongID != "" {
			found[p.VideoID] = p.SongID
			arrived = append(arrived, p)
			continue
		}
		songID, ok, err := s.locate(ctx, p, library)
		if err != nil {
			return err // an unanswered question is not a missing song
		}
		if ok {
			found[p.VideoID] = songID
			arrived = append(arrived, p)
			continue
		}
		log.Printf("worker: %s not in the library yet", displayName(p))
		passes := 0
		s.cat.Update(p, func(j *catalog.Pending) {
			j.Attempts++
			passes = j.Attempts
		})
		switch {
		case p.State == catalog.StateDownloaded && passes >= maxPendingAttempts:
			broke(p, catalog.StageLibrary, "MeTube finished it ("+p.Filename+
				") but it never appeared in Navidrome — check the folder MeTube writes to and that Navidrome scans it")
		case p.State == catalog.StateQueued && histErr == nil && passes >= lostAfter:
			broke(p, catalog.StageDownload, "MeTube no longer lists it and it is not in the library: "+
				"MeTube restarted and lost its queue, or its history was cleared")
		case p.State == catalog.StateQueued && passes >= maxPendingAttempts:
			broke(p, catalog.StageDownload, "MeTube could not be reached: "+histErr.Error())
		}
	}

	if len(arrived) > 0 {
		if err := s.file(ctx, arrived, found); err != nil {
			return err
		}
		for _, p := range arrived {
			if p.Batch != "" {
				settled[p.Batch] = true
			}
		}
	}

	// Downloads still missing need the library refreshed before the next pass can
	// see them. One incremental scan covers all of them at once.
	//
	// Triggering a scan requires an admin account. Without one the service
	// still works — it just waits for Navidrome's own scheduled scan instead
	// of asking for one — so this is reported once and never treated as fatal.
	if len(waiting) > len(arrived) || s.retagged {
		s.retagged = false
		if err := s.nd.StartScan(ctx); err != nil && !s.scanWarned {
			s.scanWarned = true
			log.Printf("cannot trigger library scans (%v). "+
				"NAVIDROME_USER needs admin rights for that; without it downloads "+
				"are filed only after Navidrome's own scheduled scan runs.", err)
		}
	}
	s.tellFiled(ctx, len(arrived))
	return nil
}

// advance moves a job to a state MeTube reported, once, and returns it as it is
// after that.
func (s *server) advance(p catalog.Pending, state catalog.JobState, stage catalog.Stage, file string) catalog.Pending {
	if p.State == state && p.Filename == file {
		return p
	}
	s.cat.Update(p, func(j *catalog.Pending) {
		j.State, j.Stage, j.Reason, j.Filename, j.Attempts = state, stage, "", file, 0
		p = *j
	})
	return p
}

// file adds found songs to the playlist and only then marks their jobs as filed.
func (s *server) file(ctx context.Context, jobs []catalog.Pending, songIDs map[string]string) error {
	s.playlistMu.Lock()
	defer s.playlistMu.Unlock()

	// The reconciler, or an earlier pass cut short, may have added them already.
	pl, err := s.nd.GetPlaylist(ctx, s.playlistID)
	if err != nil {
		return fmt.Errorf("reading playlist: %w", err)
	}
	present := make(map[string]bool, len(pl.Entry))
	for _, song := range pl.Entry {
		present[song.ID] = true
	}
	var toAdd []string
	for _, p := range jobs {
		if p.SongID != "" {
			continue // only its targets are missing
		}
		if id := songIDs[p.VideoID]; !present[id] {
			present[id] = true
			toAdd = append(toAdd, id)
		}
	}
	if len(toAdd) > 0 {
		if err := s.nd.AddToPlaylist(ctx, s.playlistID, toAdd); err != nil {
			for _, p := range jobs {
				s.cat.Update(p, func(j *catalog.Pending) {
					j.Stage, j.Reason = catalog.StagePlaylist, "could not be added to the playlist yet: "+err.Error()
				})
			}
			return fmt.Errorf("adding to playlist: %w", err)
		}
	}
	s.fileTargets(ctx, jobs, songIDs)
	for _, p := range jobs {
		if !s.cat.ResolvePending(p, songIDs[p.VideoID]) {
			continue // requested again meanwhile, or a target is still open
		}
		if p.SongID != "" {
			continue
		}
		log.Printf("job %s filed %s into %s", p.ID, displayName(p), s.cfg.playlistName)
		if p.Batch == "" {
			s.filedSinceIdle++
		}
	}
	return nil
}

// tellFiled notifies once a group of songs settles: the queue drained, or a pass
// found nothing new. Waiting for a full drain alone meant one stuck download
// silenced every notification for the songs that did arrive. Songs of a playlist
// are left to its own summary.
func (s *server) tellFiled(ctx context.Context, justFiled int) {
	inFlight := s.cat.PendingCount()
	if s.filedSinceIdle == 0 || (inFlight > 0 && justFiled > 0) {
		return
	}
	msg := fmt.Sprintf("%d song(s) added to %s.", s.filedSinceIdle, s.cfg.playlistName)
	if inFlight > 0 {
		msg += fmt.Sprintf("\n%d more still in progress (see /status).", inFlight)
	}
	msg += "\nSync Symfonium to get them."
	s.notifier.Send(ctx, "Music ready", msg, notify.PriorityDefault, "musical_note")
	s.filedSinceIdle = 0
}

// libraryLister lists the whole library the first time it is called and reuses
// the answer, so a pass over many songs costs one listing.
func (s *server) libraryLister(ctx context.Context) func() ([]navidrome.Song, error) {
	var songs []navidrome.Song
	loaded := false
	return func() ([]navidrome.Song, error) {
		if loaded {
			return songs, nil
		}
		var err error
		if songs, err = s.nd.AllSongs(ctx, 500); err != nil {
			return nil, fmt.Errorf("listing library: %w", err)
		}
		loaded = true
		return songs, nil
	}
}

// locate finds the library entry for a finished download.
//
// MeTube names the exact file it wrote, which is a far stronger signal than the
// YouTube title: channels with localized titles (the file says "Atrapado y
// Libre", YouTube's oEmbed says "Trapped and Free") can never be found by title.
// When the file is known, nothing that merely resembles the title is accepted.
// The one exception is an identical artist, title and duration, because Navidrome
// builds the path it reports from the tags unless told to report the real one.
func (s *server) locate(ctx context.Context, p catalog.Pending, library func() ([]navidrome.Song, error)) (string, bool, error) {
	// A forced download repeats a song the library may already hold. Only its own
	// file, or a song not seen before, shows that the new copy arrived.
	var before map[string]struct{}
	if p.Force {
		before = s.cat.SongIDs()
	}
	matches := func(song navidrome.Song) bool {
		_, old := before[song.ID]
		return !old && p.Matches(song.Artist, song.Title, song.Duration)
	}

	if p.Filename != "" {
		all, err := library()
		if err != nil {
			return "", false, err
		}
		// The link inside the file is the surest sign: the path a library reports
		// may be made of the tags, which are not those of the download any more.
		replaced := ""
		songs := make([]navidrome.Song, 0, len(all))
		for _, song := range all {
			link, known := youtube.LinkID(song.Comment)
			if known && link != p.VideoID {
				continue // the download of another video
			}
			songs = append(songs, song)
			if !known {
				continue
			}
			if _, old := before[song.ID]; !old {
				return song.ID, true, nil
			}
			if catalog.FileKey(song.Title+".mp3") == catalog.FileKey(p.Filename) {
				replaced = song.ID
			}
		}
		if id, ok := findByFile(songs, p.Filename); ok {
			return id, true, nil
		}
		// A forced download writes over the file the library had when both have the
		// same name, so no new song ever appears. One scan is given to show it.
		if replaced != "" && p.Attempts > 0 {
			return replaced, true, nil
		}
		want := catalog.Key(p.Artist, p.Title)
		for _, song := range songs {
			if p.Duration > 0 && song.Duration > 0 && catalog.Key(song.Artist, song.Title) == want && matches(song) {
				return song.ID, true, nil
			}
		}
		return "", false, nil
	}

	// The search runs twice when needed: once with the title as YouTube reported
	// it, and once with the normalized form, because the tags MeTube writes do not
	// always survive intact.
	queries := []string{p.Title}
	if normalized := catalog.Normalize(p.Title); normalized != "" && normalized != p.Title {
		queries = append(queries, normalized)
	}
	for _, query := range queries {
		songs, err := s.nd.SearchSongs(ctx, query, 25)
		if err != nil {
			return "", false, fmt.Errorf("searching for %q: %w", query, err)
		}
		for _, song := range songs {
			if matches(song) {
				return song.ID, true, nil
			}
		}
	}
	return "", false, nil
}

// --- downloads requested directly in MeTube ------------------------------------

// runWatcher looks for downloads songkey was never asked about.
func (s *server) runWatcher(ctx context.Context) {
	if s.cfg.watchEvery <= 0 {
		return
	}
	ticker := time.NewTicker(s.cfg.watchEvery)
	defer ticker.Stop()
	for {
		if err := s.adoptFromMeTube(ctx); err != nil {
			log.Printf("watching MeTube: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// adoptFromMeTube turns downloads started in MeTube's own page into jobs, so
// they are retried and recorded like the rest. Finished ones need nothing: the
// reconciler files them.
func (s *server) adoptFromMeTube(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	history, err := s.mt.History(ctx)
	if err != nil {
		return err
	}

	adopted := 0
	for _, e := range history {
		videoID, ok := youtube.ExtractID(e.URL)
		// Another format means it was not meant for the music library.
		if !ok || e.Where == metube.Finished || (e.Format != "" && e.Format != s.mt.Format()) {
			continue
		}
		if _, active := s.cat.Active(videoID); active {
			continue
		}
		if _, have := s.cat.FindByVideo(videoID); have {
			continue
		}
		// An entry older than the last thing known about the video is the leftover
		// of a request that already has its outcome.
		if last, known := s.cat.LastJob(videoID); known && !e.Added.After(last.Updated) {
			continue
		}
		job := s.cat.AddPending(catalog.Pending{
			VideoID: videoID, URL: "https://www.youtube.com/watch?v=" + videoID, Title: e.Title,
			State: catalog.StateQueued, Stage: catalog.StageDownload,
			Source: catalog.SourceMeTube, Folder: e.Folder,
		})
		log.Printf("job %s: found in MeTube, requested there directly: %s (%s)", job.ID, e.Title, videoID)
		adopted++
	}
	if adopted > 0 {
		s.save()
	}
	return nil
}

// --- /failed and /retry --------------------------------------------------------

// handleFailed lists every song that was asked for and never arrived.
func (s *server) handleFailed(w http.ResponseWriter, r *http.Request) {
	p := readParams(r)
	if !s.authorize(w, r, p) {
		return
	}
	failed, err := s.cat.Unresolved()
	if err != nil {
		replyError(w, wantsJSON(p), http.StatusInternalServerError, "history_unreadable", "reading job history: "+err.Error())
		return
	}
	if wantsJSON(p) {
		writeJSON(w, http.StatusOK, map[string][]jobView{"failed": viewJobs(failed)})
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "FAILED: %d\n", len(failed))
	for _, j := range failed {
		writeJob(&b, j, false)
		where := string(j.Stage)
		if where == "" {
			where = "not recorded" // failed before songkey kept the stage
		}
		fmt.Fprintf(&b, "      where: %s, %s\n", where, j.Updated.Format("2006-01-02 15:04"))
	}
	if len(failed) > 0 {
		b.WriteString("\nTry again with /retry?job=<id> or /retry?all=1")
	}
	reply(w, http.StatusOK, b.String())
}

// handleRetry starts failed jobs again, or brings a scheduled retry forward.
func (s *server) handleRetry(w http.ResponseWriter, r *http.Request) {
	p := readParams(r)
	if !s.authorize(w, r, p) {
		return
	}
	asJSON := wantsJSON(p)

	var jobs []catalog.Pending
	if p["all"] == "1" {
		failed, err := s.cat.Unresolved()
		if err != nil {
			replyError(w, asJSON, http.StatusInternalServerError, "history_unreadable", "reading job history: "+err.Error())
			return
		}
		jobs = failed
	} else {
		job, ok := s.cat.LastJob(strings.TrimSpace(p["job"]))
		if !ok {
			replyError(w, asJSON, http.StatusNotFound, "job_not_found", "no job with that id")
			return
		}
		if job.State != catalog.StateFailed && job.State != catalog.StateRetrying {
			replyError(w, asJSON, http.StatusConflict, "not_retryable",
				fmt.Sprintf("job %s is %s, only failed jobs can be retried", job.ID, job.State))
			return
		}
		// An old job id may name a song that has been requested again since.
		if active, busy := s.cat.Active(job.VideoID); busy && active.ID != job.ID {
			replyError(w, asJSON, http.StatusConflict, "not_retryable",
				fmt.Sprintf("that song is already being handled by job %s", active.ID))
			return
		}
		if _, have := s.cat.FindByVideo(job.VideoID); have {
			replyError(w, asJSON, http.StatusConflict, "not_retryable", "that song is already in the library")
			return
		}
		jobs = []catalog.Pending{job}
	}

	started := make([]catalog.Pending, 0, len(jobs))
	for _, old := range jobs {
		started = append(started, s.cat.AddPending(again(old)))
	}
	s.save()
	for _, job := range started {
		s.dispatch(job)
	}

	if asJSON {
		writeJSON(w, http.StatusAccepted, map[string][]jobView{"retrying": viewJobs(started)})
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "RETRYING: %d\n", len(started))
	for _, j := range started {
		fmt.Fprintf(&b, "  [%s] %s\n", j.ID, displayName(j))
	}
	reply(w, http.StatusAccepted, strings.TrimRight(b.String(), "\n"))
}

// again is a fresh request for the song of an earlier job.
func again(old catalog.Pending) catalog.Pending {
	job := catalog.Pending{
		VideoID: old.VideoID, URL: old.URL, Title: old.Title, Artist: old.Artist, Duration: old.Duration,
		Force: old.Force, State: catalog.StateReceived, Stage: old.Stage, Playlist: old.Playlist,
		Batch: old.Batch, BatchName: old.BatchName, Source: old.Source, Folder: old.Folder,
		Targets: old.FreshTargets(), Album: old.Album,
	}
	if job.URL == "" {
		job.URL = "https://www.youtube.com/watch?v=" + old.VideoID
	}
	return job
}

// jobDetail gathers everything recorded about one job.
func (s *server) jobDetail(job catalog.Pending) jobDetailView {
	d := jobDetailView{jobView: viewJob(job), Events: []eventView{}}
	events, err := s.cat.Events(job.ID)
	if err != nil {
		log.Printf("reading job history: %v", err)
	}
	for _, e := range events {
		d.Events = append(d.Events, eventView{Time: e.Time, State: string(e.State), Stage: string(e.Stage), Detail: e.Detail})
	}
	if job.Playlist != "" {
		songs, err := s.cat.BatchJobs(job.ID)
		if err != nil {
			log.Printf("reading job history: %v", err)
		}
		d.Songs = viewJobs(songs)
	}
	return d
}

// writeDetail prints the history of a job and the songs of a playlist.
func writeDetail(b *strings.Builder, d jobDetailView) {
	if len(d.Events) > 0 {
		b.WriteString("\nHISTORY\n")
	}
	for _, e := range d.Events {
		fmt.Fprintf(b, "  %s  %-10s %s", e.Time.Format("2006-01-02 15:04:05"), e.State, e.Stage)
		if e.Detail != "" {
			fmt.Fprintf(b, ": %s", e.Detail)
		}
		b.WriteByte('\n')
	}
	if len(d.Songs) > 0 {
		fmt.Fprintf(b, "\nSONGS: %d\n", len(d.Songs))
	}
	for _, j := range d.Songs {
		name := j.Title
		if j.Artist != "" {
			name = j.Artist + " - " + j.Title
		}
		fmt.Fprintf(b, "  [%s] %-10s %s\n", j.ID, j.State, name)
		if j.Reason != "" {
			fmt.Fprintf(b, "      why: %s\n", j.Reason)
		}
	}
}
