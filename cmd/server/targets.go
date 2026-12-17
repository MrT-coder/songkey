package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/navidrome"
	"github.com/MrT-coder/songkey/internal/notify"
)

// A request may name one more playlist with target=<id>. Every song still goes
// into the main playlist first; the target comes on top, so a problem with it
// never costs the song, and never causes a second download.

// targetTries is how many worker passes may fail to add a song to its target
// before that is reported as failed.
const targetTries = 5

// wantedTarget reads and checks the target of a request. It returns false after
// answering the request itself, when the target cannot be used.
//
// Naming the main playlist asks for nothing extra, so it counts as no target.
func (s *server) wantedTarget(w http.ResponseWriter, r *http.Request, p map[string]string, asJSON bool) ([]catalog.Target, bool) {
	id := strings.TrimSpace(p["target"])
	if id == "" || id == s.playlistID {
		return nil, true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	all, err := s.nd.Playlists(ctx)
	if err != nil {
		log.Printf("checking target playlist: %v", err)
		replyError(w, asJSON, http.StatusBadGateway, "target_unavailable",
			"could not check the target playlist, Navidrome did not answer. Nothing was requested.")
		return nil, false
	}
	for _, pl := range all {
		if pl.ID != id {
			continue
		}
		if !s.nd.CanEdit(pl) {
			replyError(w, asJSON, http.StatusForbidden, "target_not_writable",
				fmt.Sprintf("songkey cannot add songs to %q: it is a smart playlist or belongs to another user", pl.Name))
			return nil, false
		}
		return []catalog.Target{{ID: pl.ID, Name: pl.Name, State: catalog.TargetPending}}, true
	}
	replyError(w, asJSON, http.StatusNotFound, "target_not_found", "no playlist with that id (see /playlists)")
	return nil, false
}

// delivery is one song on its way into one target.
type delivery struct {
	songID string
	target catalog.Target
	hold   bool // not this time: Navidrome could not say whether it has the song
}

// deliver adds songs to their targets, each playlist in as few requests as
// possible, and writes the outcome into list. What may still work later stays
// pending, with the reason.
func (s *server) deliver(ctx context.Context, list []delivery) {
	groups := make(map[string][]int)
	var order []string
	for i, d := range list {
		if d.hold || d.target.State != catalog.TargetPending {
			continue
		}
		if _, seen := groups[d.target.ID]; !seen {
			order = append(order, d.target.ID)
		}
		groups[d.target.ID] = append(groups[d.target.ID], i)
	}
	for _, playlistID := range order {
		ids := make([]string, 0, len(groups[playlistID]))
		for _, i := range groups[playlistID] {
			ids = append(ids, list[i].songID)
		}
		added, err := s.addTo(ctx, playlistID, ids)
		for _, i := range groups[playlistID] {
			t := &list[i].target
			switch {
			case err != nil:
				t.Tries++
				t.Reason = err.Error()
				if navidrome.Final(err) {
					t.State = catalog.TargetFailed
				}
			case added[list[i].songID]:
				t.State, t.Reason = catalog.TargetAdded, ""
			default:
				t.State, t.Reason = catalog.TargetPresent, ""
			}
		}
	}
}

// addTo adds the songs a playlist does not have yet and tells which those were.
func (s *server) addTo(ctx context.Context, playlistID string, songIDs []string) (map[string]bool, error) {
	s.targetMu.Lock()
	defer s.targetMu.Unlock()

	pl, err := s.nd.GetPlaylist(ctx, playlistID)
	if err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(pl.Entry))
	for _, song := range pl.Entry {
		present[song.ID] = true
	}
	added := make(map[string]bool)
	var toAdd []string
	for _, id := range songIDs {
		if !present[id] {
			present[id], added[id] = true, true
			toAdd = append(toAdd, id)
		}
	}
	const chunk = 100 // one huge request could time out half done
	for start := 0; start < len(toAdd); start += chunk {
		if err := s.nd.AddToPlaylist(ctx, playlistID, toAdd[start:min(start+chunk, len(toAdd))]); err != nil {
			return nil, err
		}
	}
	return added, nil
}

// fileTargets takes songs that just reached the main playlist to their targets.
// A job with a target still open stays active, so the next pass goes on with it,
// also after a restart.
func (s *server) fileTargets(ctx context.Context, jobs []catalog.Pending, songIDs map[string]string) {
	var list []delivery
	var owners []catalog.Pending
	for _, p := range jobs {
		live, ok := s.cat.Active(p.VideoID)
		if !ok || live.ID != p.ID {
			continue
		}
		start := len(list)
		for _, t := range live.PendingTargets() {
			list = append(list, delivery{songID: songIDs[p.VideoID], target: t})
			owners = append(owners, live)
		}
		if live.SongID != "" { // found some time ago, not just now
			s.checkSong(ctx, list[start:])
		}
	}
	if len(list) == 0 {
		return
	}
	s.deliver(ctx, list)

	var failed []string
	reason := ""
	for i, d := range list {
		t, job := d.target, owners[i]
		if t.State == catalog.TargetPending && t.Tries >= targetTries {
			t.State = catalog.TargetFailed
		}
		s.cat.SettleTargets(job, []catalog.Target{t})
		switch t.State {
		case catalog.TargetPending:
			if job.SongID != "" {
				continue // its reason says why there was no download
			}
			s.cat.Update(job, func(p *catalog.Pending) {
				p.Stage = catalog.StagePlaylist
				p.Reason = fmt.Sprintf("it is in %s, but could not be added to %s yet: %s", s.cfg.playlistName, t.Name, t.Reason)
			})
		case catalog.TargetFailed:
			log.Printf("job %s: not added to %s: %s", job.ID, t.Name, t.Reason)
			failed, reason = append(failed, "- "+displayName(job)+" (for "+t.Name+")"), t.Reason
		default:
			log.Printf("job %s: %s in %s", job.ID, t.State, t.Name)
		}
	}
	if len(failed) > 0 {
		total := len(failed)
		if total > 8 {
			failed = append(failed[:8], fmt.Sprintf("...and %d more", total-8))
		}
		s.notifier.Send(ctx, fmt.Sprintf("%d song(s) not added to the chosen playlist", total),
			fmt.Sprintf("%s is not affected. Reason: %s\n%s",
				s.cfg.playlistName, reason, strings.Join(failed, "\n")),
			notify.PriorityHigh, "warning")
	}
}

// songGone is why a song that was in the library cannot go into a target.
const songGone = "it is no longer in the library; send it again with force=1"

// toTarget describes the job that takes a song the library has to its targets.
// The worker does the rest, with its retries, and a restart does not lose it.
func toTarget(job catalog.Pending, track catalog.Track, targets []catalog.Target, reason string) catalog.Pending {
	job.State, job.Stage, job.Reason = catalog.StateDownloaded, catalog.StagePlaylist, reason
	job.SongID, job.Targets = libraryID(track), targets
	return job
}

// libraryID is the Navidrome id of a track. An old record may lack it, and then
// the answer is an id Navidrome does not have, which ends as songGone.
func libraryID(track catalog.Track) string {
	if track.SongID == "" {
		return "unknown"
	}
	return track.SongID
}

// fileNow tries once to add a library song to its targets while the request
// waits, so the reply can usually tell the outcome. What did not work for now
// stays pending.
func (s *server) fileNow(ctx context.Context, track catalog.Track, targets []catalog.Target) []catalog.Target {
	list := make([]delivery, len(targets))
	for i, t := range targets {
		list[i] = delivery{songID: libraryID(track), target: t}
	}
	s.checkSong(ctx, list)
	s.deliver(ctx, list)
	out := make([]catalog.Target, len(list))
	for i, d := range list {
		out[i] = d.target
	}
	return out
}

// checkSong makes sure the library still has the song of these deliveries.
func (s *server) checkSong(ctx context.Context, list []delivery) {
	if len(list) == 0 {
		return
	}
	err := s.nd.CheckSong(ctx, list[0].songID)
	for i := range list {
		switch {
		case navidrome.Final(err):
			list[i].target.State, list[i].target.Reason = catalog.TargetFailed, songGone
		case err != nil:
			list[i].hold = true
			list[i].target.Tries++
			list[i].target.Reason = err.Error()
		}
	}
}

// targetLine says in words where a target stands.
func targetLine(t catalog.Target) string {
	switch t.State {
	case catalog.TargetAdded:
		return "Added to " + t.Name + "."
	case catalog.TargetPresent:
		return "It was already in " + t.Name + "."
	case catalog.TargetFailed:
		return "NOT added to " + t.Name + ": " + t.Reason
	default:
		return "It will also go into " + t.Name + "."
	}
}

func targetLines(list []catalog.Target) string {
	lines := make([]string, len(list))
	for i, t := range list {
		lines[i] = targetLine(t)
	}
	return strings.Join(lines, "\n")
}

// handlePlaylists lists the playlists a request may name as its target.
func (s *server) handlePlaylists(w http.ResponseWriter, r *http.Request) {
	p := readParams(r)
	if !s.authorize(w, r, p) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	all, err := s.nd.Playlists(ctx)
	if err != nil {
		log.Printf("listing playlists: %v", err)
		replyError(w, wantsJSON(p), http.StatusBadGateway, "navidrome_unreachable", "Navidrome did not answer")
		return
	}
	out := make([]libraryPlaylistView, 0, len(all))
	for _, pl := range all {
		main := pl.ID == s.playlistID
		if main || s.nd.CanEdit(pl) {
			out = append(out, libraryPlaylistView{ID: pl.ID, Name: pl.Name, SongCount: pl.SongCount, Default: main})
		}
	}
	if wantsJSON(p) {
		writeJSON(w, http.StatusOK, map[string][]libraryPlaylistView{"playlists": out})
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "PLAYLISTS: %d\n", len(out))
	for _, pl := range out {
		fmt.Fprintf(&b, "  %s  %s (%d songs)", pl.ID, pl.Name, pl.SongCount)
		if pl.Default {
			b.WriteString("  [every song goes here]")
		}
		b.WriteByte('\n')
	}
	reply(w, http.StatusOK, strings.TrimRight(b.String(), "\n"))
}
