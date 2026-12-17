package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/deezer"
	"github.com/MrT-coder/songkey/internal/id3"
	"github.com/MrT-coder/songkey/internal/navidrome"
	"github.com/MrT-coder/songkey/internal/youtube"
)

// shop is a catalogue with one album, or one that does not answer.
type shop struct{ err error }

func (s shop) Search(context.Context, string) ([]deezer.Track, error) {
	t := deezer.Track{ID: 2, Title: "Song", Duration: 200, Artist: deezer.Artist{Name: "Band"}}
	t.Album.ID, t.Album.Title = 1, "Real"
	return []deezer.Track{t}, s.err
}
func (s shop) SearchAlbums(context.Context, string) ([]deezer.Album, error) { return nil, s.err }
func (s shop) Album(context.Context, int64) (deezer.Album, error) {
	a := deezer.Album{ID: 1, Title: "Real", Artist: deezer.Artist{Name: "Band"}, Type: "album", ReleaseDate: "2020-01-01", Total: 2}
	a.Tracks.Data = []deezer.Track{{ID: 1, Title: "Other"}, {ID: 2, Title: "Song", Duration: 200}}
	return a, s.err
}

// tagging is a world whose MeTube writes real files.
func tagging(t *testing.T, albums shop) *world {
	w := newWorld(t)
	w.cfg.musicDir = t.TempDir()
	w.albums = albums
	return w
}

// writes puts a file in the music folder the way MeTube leaves it.
func (w *world) writes(videoID, file string) string {
	w.t.Helper()
	comment := "purl\x00" + url(videoID)
	body := append([]byte("TXXX\x00\x00\x00"), byte(len(comment)+1), 0, 0, 0)
	body = append(body, comment...)
	data := append([]byte("ID3\x03\x00\x00\x00\x00\x00"), byte(len(body)))
	path := filepath.Join(w.cfg.musicDir, file)
	if err := os.WriteFile(path, append(append(data, body...), 0xFF, 0xFB, 1, 2, 3), 0o644); err != nil {
		w.t.Fatal(err)
	}
	w.finish(videoID, file)
	return path
}

func song(videoID, title string) catalog.Pending {
	p := queued(videoID, title)
	p.Duration = 200
	return p
}

func TestDownloadIsTaggedAndThenFoundByItsLink(t *testing.T) {
	w := tagging(t, shop{})
	w.library = []navidrome.Song{{ID: "old", Title: "Other", Artist: "BAND", AlbumArtist: "BAND", Album: "REAL", Year: 2019}}
	w.cat.AddPending(song("vid00000001", "Band - Song (Official Video)"))
	path := w.writes("vid00000001", "Band - Song (Official Video).mp3")
	w.pass()

	got, err := id3.Read(path)
	want := id3.Tags{Artist: "BAND", AlbumArtist: "BAND", Album: "REAL", Track: "2/2", Year: "2019", Link: url("vid00000001")}
	if err != nil || got != want {
		t.Fatalf("tags = %+v, %v; want %+v", got, err, want)
	}
	if j := w.job("vid00000001"); j.State != catalog.StateDownloaded || j.Tagged != "tagged: BAND · REAL · track 2/2 · 2019" {
		t.Fatalf("job = %+v", j)
	}

	// The library now reports a path made of the new tags.
	w.library = append(w.library, navidrome.Song{ID: "new", Title: "Renamed", Artist: "BAND", Path: "BAND/REAL/02 - x.mp3", Comment: url("vid00000001")})
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateFiled || j.SongID != "new" && len(w.playlist) != 1 {
		t.Fatalf("job = %+v, playlist %v", j, w.playlist)
	}
	events, _ := w.cat.Events(w.job("vid00000001").ID)
	seen := false
	for _, e := range events {
		seen = seen || strings.HasPrefix(e.Detail, "tagged: ")
	}
	if !seen {
		t.Errorf("the history does not say how it was tagged: %+v", events)
	}
}

func TestWithoutMusicDirNothingChanges(t *testing.T) {
	w := tagging(t, shop{})
	w.cat.AddPending(song("vid00000001", "Band - Song"))
	path := w.writes("vid00000001", "a.mp3")
	before, _ := os.ReadFile(path)
	w.cfg.musicDir = ""
	w.pass()
	if after, _ := os.ReadFile(path); string(after) != string(before) || w.job("vid00000001").Tagged != "" {
		t.Error("the file was touched")
	}
}

// Whatever goes wrong with the tags, the song still reaches the playlist.
func TestTagProblemsNeverCostTheSong(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(w *world)
		note    string
	}{
		"missing file": {func(w *world) { w.finish("vid00000001", "nowhere.mp3") }, "not in MUSIC_DIR"},
		"outside":      {func(w *world) { w.finish("vid00000001", "../../etc/x.mp3") }, "outside the music folder"},
		"link outside": {func(w *world) {
			other := filepath.Join(t.TempDir(), "x.mp3")
			_ = os.WriteFile(other, []byte{0xFF, 0xFB, 1}, 0o644)
			_ = os.Symlink(other, filepath.Join(w.cfg.musicDir, "l.mp3"))
			w.finish("vid00000001", "l.mp3")
		}, "outside the music folder"},
		"another format": {func(w *world) { w.finish("vid00000001", "a.m4a") }, "only mp3"},
		"not audio": {func(w *world) {
			_ = os.WriteFile(filepath.Join(w.cfg.musicDir, "a.mp3"), []byte("hello"), 0o644)
			w.finish("vid00000001", "a.mp3")
		}, "not an mp3"},
		"no link": {func(w *world) {
			_ = os.WriteFile(filepath.Join(w.cfg.musicDir, "a.mp3"), []byte{0xFF, 0xFB, 1}, 0o644)
			w.finish("vid00000001", "a.mp3")
		}, "does not say which video"},
		"another video": {func(w *world) { w.writes("vid00000002", "a.mp3"); w.done = nil; w.finish("vid00000001", "a.mp3") }, "another video"},
	} {
		w := tagging(t, shop{})
		w.cat.AddPending(song("vid00000001", "Band - Song"))
		c.prepare(w)
		w.library = []navidrome.Song{{ID: "s1", Title: "x", Comment: url("vid00000001")}}
		w.pass()
		j := w.job("vid00000001")
		if j.State != catalog.StateFiled || !strings.Contains(j.Tagged, c.note) {
			t.Errorf("%s: job = %+v, want it filed and a note with %q", name, j, c.note)
		}
	}
}

func TestUnansweredLookupWaitsAndThenGoesOnWithoutIt(t *testing.T) {
	w := tagging(t, shop{err: errors.New("offline")})
	w.library = []navidrome.Song{{ID: "s0", Title: "x", Comment: url("vid00000009")}}
	w.cat.AddPending(song("vid00000001", "Band - Song"))
	path := w.writes("vid00000001", "a.mp3")
	for i := 1; i < lookupTries; i++ {
		w.pass()
		if j := w.job("vid00000001"); j.Tagged != "" || j.State != catalog.StateDownloaded {
			t.Fatalf("pass %d: job = %+v, want it waiting", i, j)
		}
	}
	w.pass()
	if got, _ := id3.Read(path); got.Artist != "Band" || got.Album != "Song" {
		t.Errorf("tags = %+v, want a single of Band", got)
	}
}

// The songs of an album arrive together, before the library lists any of them.
func TestSongsOfAnAlbumPlaylistAgree(t *testing.T) {
	w := tagging(t, shop{})
	job := w.cat.AddPending(catalog.Pending{VideoID: playlistKey("OLAK5uy_x"), Playlist: "OLAK5uy_x", State: catalog.StateReceived})
	songs, _, ok := w.expand(job, youtube.Playlist{Title: "Album - Debut", Unavailable: 1, Entries: []youtube.Meta{
		{ID: "vid00000001", Title: "One", Artist: "Band", Duration: 100, Index: 1},
		{ID: "vid00000003", Title: "Three", Artist: "Band, Guest", Duration: 100, Index: 3},
		{ID: "vid00000004", Title: "Four", Artist: "band", Duration: 100, Index: 4},
	}})
	if !ok || len(songs) != 3 {
		t.Fatalf("expand() = %+v, %v", songs, ok)
	}
	var files []string
	for i, p := range songs {
		w.cat.Update(p, func(j *catalog.Pending) { j.State = catalog.StateQueued })
		files = append(files, w.writes(p.VideoID, fmt.Sprintf("%d.mp3", i)))
	}
	w.pass()
	for i, track := range []string{"1/4", "3/4", "4/4"} {
		got, _ := id3.Read(files[i])
		if got.Artist != "Band" || got.AlbumArtist != "Band" || got.Album != "Debut" || got.Track != track {
			t.Errorf("song %d: %+v", i, got)
		}
	}
}

func TestAlbumOf(t *testing.T) {
	pl := youtube.Playlist{Title: "Album - Duets", Entries: []youtube.Meta{{Artist: "A"}, {Artist: "B"}, {Artist: "C"}}}
	if got := albumOf(catalog.Pending{Playlist: "PLsomething"}, pl, 100); got != nil {
		t.Errorf("an ordinary playlist is not an album: %+v", got)
	}
	got := albumOf(catalog.Pending{Playlist: "OLAK5uy_x"}, pl, 100)
	if got == nil || *got != (catalog.Album{Name: "Duets", Artist: "Various Artists", Total: 3}) {
		t.Errorf("got %+v", got)
	}
	if got := albumOf(catalog.Pending{Playlist: "OLAK5uy_x"}, pl, 3); got.Total != 0 {
		t.Errorf("total = %d for a list that was cut", got.Total)
	}
}

// A forced download may replace the very file the library had.
func TestForcedDownloadOverTheSameFileIsFound(t *testing.T) {
	w := tagging(t, shop{})
	w.library = []navidrome.Song{{ID: "s1", Title: "Band - Song", Artist: "Band", Duration: 200, Path: "Band/Real/02 - Band - Song.mp3", Comment: url("vid00000001")}}
	w.cat.Add(catalog.Track{SongID: "s1", VideoID: "vid00000001", Title: "Song", Artist: "Band"})
	p := song("vid00000001", "Band - Song")
	p.Force = true
	w.cat.AddPending(p)
	w.writes("vid00000001", "Band - Song.mp3")
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateDownloaded {
		t.Fatalf("filed before the library was scanned: %+v", j)
	}
	w.pass()
	if j := w.job("vid00000001"); j.State != catalog.StateFiled {
		t.Fatalf("job = %+v, want it filed", j)
	}
}

// Under another name it is another file, and the old song proves nothing.
func TestForcedDownloadWithAnotherNameWaitsForItsFile(t *testing.T) {
	w := tagging(t, shop{})
	w.cfg.musicDir = ""
	w.library = []navidrome.Song{{ID: "s1", Title: "Song", Artist: "Band", Duration: 200, Path: "Band/Song.mp3", Comment: url("vid00000001")}}
	w.cat.Add(catalog.Track{SongID: "s1", VideoID: "vid00000001", Title: "Song", Artist: "Band"})
	p := song("vid00000001", "Song")
	p.Force = true
	w.cat.AddPending(p)
	w.finish("vid00000001", "Song (new rip).mp3")
	for i := 0; i < 3; i++ {
		w.pass()
	}
	if j := w.job("vid00000001"); j.State != catalog.StateDownloaded || len(w.playlist) != 0 {
		t.Fatalf("job = %+v, playlist %v; want it still waiting", j, w.playlist)
	}
}

func TestRetriedDownloadIsTaggedAgain(t *testing.T) {
	w := tagging(t, shop{})
	w.library = []navidrome.Song{{ID: "s0", Title: "x"}}
	w.cat.AddPending(song("vid00000001", "Band - Song"))
	w.writes("vid00000001", "a.mp3")
	w.pass()
	w.retryOrFail(w.job("vid00000001"), catalog.StageLibrary, "it never appeared")
	w.due("vid00000001")
	w.pass()
	w.until("the retry", func() bool { return w.job("vid00000001").State == catalog.StateQueued })
	w.done = nil
	path := w.writes("vid00000001", "a.mp3")
	w.pass()
	if got, _ := id3.Read(path); got.Album != "Real" {
		t.Errorf("tags of the second download = %+v", got)
	}
}

func TestParseAliases(t *testing.T) {
	got, err := parseAliases(" bhaviboi = Bhavi ;Blonded=Frank Ocean; ")
	if err != nil || len(got) != 2 || got["bhaviboi"] != "Bhavi" || got["Blonded"] != "Frank Ocean" {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := parseAliases("nothing"); err == nil {
		t.Error("accepted a name without its artist")
	}
}
