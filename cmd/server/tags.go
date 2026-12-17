package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/id3"
	"github.com/MrT-coder/songkey/internal/navidrome"
	"github.com/MrT-coder/songkey/internal/tidy"
	"github.com/MrT-coder/songkey/internal/youtube"
)

// Tagging happens between MeTube finishing a file and the library being asked
// for it. It is optional, and nothing that goes wrong here stops a song from
// being filed: the file simply keeps the tags it came with.

const (
	// tagBudget bounds the tagging of one worker pass; the rest waits for the next.
	tagBudget = time.Minute
	// lookupTries is how many passes wait for an album lookup that gets no answer.
	lookupTries = 3
	// recentTags bounds what is remembered of songs the library may not list yet.
	recentTags = 300
)

// checkMusicDir reports at startup whether the music folder can be used, and
// removes what a power cut may have left half written.
func (s *server) checkMusicDir() {
	dir := s.cfg.musicDir
	if dir == "" {
		return
	}
	for _, pattern := range []string{id3.TempPattern, filepath.Join("*", id3.TempPattern)} {
		left, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, path := range left {
			_ = os.Remove(path)
		}
	}
	f, err := os.CreateTemp(dir, id3.TempPattern)
	if err != nil {
		log.Printf("MUSIC_DIR cannot be written to, so downloads keep the tags YouTube gives them: %v", err)
		return
	}
	f.Close()
	_ = os.Remove(f.Name())
	log.Printf("downloads are tagged with their album in %s", dir)
}

// tagDownloads settles the tags of the finished downloads and returns the jobs
// that can be looked for in the library. The others wait for the next pass.
func (s *server) tagDownloads(ctx context.Context, jobs []catalog.Pending, library func() ([]navidrome.Song, error)) []catalog.Pending {
	if s.cfg.musicDir == "" {
		return jobs
	}
	ctx, cancel := context.WithTimeout(ctx, tagBudget)
	defer cancel()

	var known *tidy.Library
	ready := make([]catalog.Pending, 0, len(jobs))
	for _, p := range jobs {
		if p.State != catalog.StateDownloaded || p.Filename == "" || p.Tagged != "" || p.SongID != "" {
			ready = append(ready, p)
			continue
		}
		if ctx.Err() != nil {
			continue
		}
		if known == nil {
			songs, err := library()
			if err != nil {
				log.Printf("worker: tags: %v", err)
				return ready // without it an album could be written in two ways
			}
			known = s.knownAlbums(songs)
		}
		tags, changed, err := s.tag(ctx, p, known)
		var unanswered *lookupError
		if errors.As(err, &unanswered) && (ctx.Err() != nil || p.Attempts+1 < lookupTries) {
			log.Printf("worker: %s: %v, trying again", displayName(p), err)
			if ctx.Err() == nil { // running out of time is not the catalogue's fault
				s.cat.Update(p, func(j *catalog.Pending) { j.Attempts++ })
			}
			continue
		}
		if unanswered != nil {
			tags, changed, err = s.tagWith(ctx, nil, p, known)
		}
		note := describe(tags)
		if err != nil {
			note = "tags left as they came: " + err.Error()
		} else {
			entry := tidy.Entry{Artist: tags.Artist, AlbumArtist: tags.AlbumArtist, Album: tags.Album, Year: tags.Year}
			known.Remember(entry)
			if s.recent = append(s.recent, entry); len(s.recent) > recentTags {
				s.recent = s.recent[len(s.recent)-recentTags:]
			}
		}
		s.retagged = s.retagged || changed
		log.Printf("job %s: %s: %s", p.ID, displayName(p), note)
		s.cat.Update(p, func(j *catalog.Pending) {
			j.Tagged, j.Reason, j.Attempts = note, note, 0
			p = *j
		})
		ready = append(ready, p)
	}
	return ready
}

// knownAlbums reads how the library spells its artists and albums. Songs whose
// tags are not settled are left out: they still say what YouTube does.
func (s *server) knownAlbums(songs []navidrome.Song) *tidy.Library {
	raw := map[string]bool{}
	for _, p := range s.cat.Pending() {
		raw[p.VideoID] = p.Tagged == "" && p.SongID == ""
	}
	entries := make([]tidy.Entry, 0, len(songs))
	for _, song := range songs {
		if id, ok := youtube.LinkID(song.Comment); ok && raw[id] {
			continue
		}
		e := tidy.Entry{Artist: song.Artist, AlbumArtist: song.AlbumArtist, Album: song.Album}
		if song.Year > 0 {
			e.Year = strconv.Itoa(song.Year)
		}
		entries = append(entries, e)
	}
	known := tidy.NewLibrary(entries, s.cfg.artistAliases)
	for _, e := range s.recent {
		known.Remember(e)
	}
	return known
}

// lookupError is an album lookup that got no answer, as opposed to one that
// found nothing.
type lookupError struct{ err error }

func (e *lookupError) Error() string { return "the album could not be looked up: " + e.err.Error() }
func (e *lookupError) Unwrap() error { return e.err }

func (s *server) tag(ctx context.Context, p catalog.Pending, known *tidy.Library) (id3.Tags, bool, error) {
	return s.tagWith(ctx, s.albums, p, known)
}

// tagWith writes the tags of one download and reports whether its file changed.
func (s *server) tagWith(ctx context.Context, albums tidy.Catalogue, p catalog.Pending, known *tidy.Library) (tags id3.Tags, changed bool, err error) {
	// Titles and files come from outside. Whatever they hold, the worker goes on.
	defer func() {
		if r := recover(); r != nil {
			tags, changed, err = id3.Tags{}, false, fmt.Errorf("internal error: %v", r)
		}
	}()
	path, err := s.musicFile(p)
	if err != nil {
		return tags, false, err
	}
	have, err := id3.Read(path)
	if err != nil {
		return tags, false, err
	}
	// The link is the proof that this is the right file, and how the library will
	// be searched for it once its tags are others.
	id, ok := youtube.LinkID(have.Link)
	if !ok {
		return tags, false, fmt.Errorf("%s does not say which video it comes from", p.Filename)
	}
	if id != p.VideoID {
		return tags, false, fmt.Errorf("%s is the download of another video", p.Filename)
	}
	tags, err = tidy.Decide(ctx, albums, known, tidy.Song{
		Title: p.Title, Artist: p.Artist, Duration: p.Duration, Tags: have, Album: p.Album, Playlist: p.BatchName,
	})
	if err != nil {
		return tags, false, &lookupError{err}
	}
	if tags.Artist == "" || tags.AlbumArtist == "" || tags.Album == "" {
		return tags, false, errors.New("nothing says who the artist is")
	}
	after := have
	after.Artist, after.AlbumArtist, after.Album = tags.Artist, tags.AlbumArtist, tags.Album
	if tags.Track != "" {
		after.Track = tags.Track
	}
	give := tags
	switch tags.Year {
	case "":
	case id3.NoYear:
		tags.Year, after.Year = "", ""
	default:
		after.Year = tags.Year
	}
	if after == have {
		return tags, false, nil
	}
	return tags, true, id3.Write(path, give)
}

// musicFile finds the file MeTube reported, never outside the music folder.
func (s *server) musicFile(p catalog.Pending) (string, error) {
	if !strings.EqualFold(filepath.Ext(p.Filename), ".mp3") {
		return "", errors.New("only mp3 files can be tagged")
	}
	root, err := filepath.EvalSymlinks(s.cfg.musicDir)
	if err != nil {
		return "", err
	}
	folders := []string{p.Folder, s.cfg.metubeFolder, ""}
	for _, folder := range folders {
		name := filepath.Join(filepath.FromSlash(folder), filepath.FromSlash(p.Filename))
		if !filepath.IsLocal(name) {
			return "", errors.New("the file is outside the music folder")
		}
		path, err := filepath.EvalSymlinks(filepath.Join(root, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if inside, err := filepath.Rel(root, path); err != nil || !filepath.IsLocal(inside) {
			return "", errors.New("the file is outside the music folder")
		}
		return path, nil
	}
	return "", errors.New("the file is not in MUSIC_DIR, which must be the folder MeTube downloads to")
}

// describe is how the tags are shown in the history of a job.
func describe(t id3.Tags) string {
	out := "tagged: " + t.Artist + " · " + t.Album
	if t.Artist != t.AlbumArtist {
		out += " (" + t.AlbumArtist + ")"
	}
	if t.Track != "" {
		out += " · track " + t.Track
	}
	if t.Year != "" {
		out += " · " + t.Year
	}
	return out
}

var albumPrefix = regexp.MustCompile(`^(?i)(album|ep|single)\s+-\s+`)

// albumOf recognises a playlist YouTube made out of an album and returns what it
// tells about each of its songs, or nil for any other playlist.
func albumOf(job catalog.Pending, pl youtube.Playlist, limit int) *catalog.Album {
	if !strings.HasPrefix(job.Playlist, "OLAK5uy_") {
		return nil
	}
	a := &catalog.Album{Name: strings.TrimSpace(albumPrefix.ReplaceAllString(pl.Title, ""))}
	if a.Name == "" {
		return nil
	}
	if n := len(pl.Entries) + pl.Unavailable; n < limit {
		a.Total = n
	}
	// The album belongs to whoever signs most of its songs. When nobody does, one
	// name for all of them still keeps it in one piece.
	votes, names, named := map[string]int{}, map[string]string{}, 0
	for _, e := range pl.Entries {
		if key := catalog.Fold(e.Artist); key != "" {
			named++
			if names[key] == "" {
				names[key] = e.Artist
			}
			if votes[key]++; votes[key]*2 > len(pl.Entries) {
				a.Artist = names[key]
			}
		}
	}
	if a.Artist == "" && named > 0 {
		a.Artist = tidy.Various
	}
	return a
}

// parseAliases reads "Other name=Artist; Another=Artist".
func parseAliases(text string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(text, ";") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		from, to, _ := strings.Cut(part, "=")
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if from == "" || to == "" {
			return nil, fmt.Errorf("%q is not in the form Name=Artist", part)
		}
		out[from] = to
	}
	return out, nil
}
