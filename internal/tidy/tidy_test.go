package tidy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/deezer"
	"github.com/MrT-coder/songkey/internal/id3"
)

// shelf is a small catalogue. Searches return every song whose title is in the
// query, in the order of the shelf.
type shelf struct {
	albums []deezer.Album
	err    error
	asked  []string
}

func (s *shelf) add(id int64, artist, title, kind, date string, tracks ...deezer.Track) *shelf {
	a := deezer.Album{ID: id, Title: title, Artist: deezer.Artist{Name: artist}, Type: kind, ReleaseDate: date, Total: len(tracks)}
	for i, t := range tracks {
		t.ID, t.Artist = id*100+int64(i), a.Artist
		t.Album.ID, t.Album.Title = id, title
		a.Tracks.Data = append(a.Tracks.Data, t)
	}
	s.albums = append(s.albums, a)
	return s
}

func (s *shelf) Search(_ context.Context, query string) (out []deezer.Track, err error) {
	s.asked = append(s.asked, query)
	for _, a := range s.albums {
		for _, t := range a.Tracks.Data {
			if strings.Contains(catalog.Fold(query), catalog.Fold(cleanTitle(t.Title))) {
				out = append(out, t)
			}
		}
	}
	return out, s.err
}

func (s *shelf) SearchAlbums(_ context.Context, query string) (out []deezer.Album, err error) {
	for _, a := range s.albums {
		if strings.Contains(catalog.Fold(query), catalog.Fold(editionPattern.ReplaceAllString(a.Title, ""))) {
			out = append(out, a)
		}
	}
	return out, s.err
}

func (s *shelf) Album(_ context.Context, id int64) (deezer.Album, error) {
	for _, a := range s.albums {
		if a.ID == id {
			return a, s.err
		}
	}
	return deezer.Album{}, errors.New("no such album")
}

func track(title string, seconds int) deezer.Track {
	return deezer.Track{Title: title, Duration: seconds}
}

func decide(t *testing.T, cat Catalogue, lib *Library, s Song) id3.Tags {
	t.Helper()
	got, err := Decide(context.Background(), cat, lib, s)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func sayonara() *shelf {
	return new(shelf).
		add(1, "Álvaro Díaz", "MAMI SIEMPRE SABE", "single", "2024-05-01", track("MAMI SIEMPRE SABE", 190)).
		add(2, "Álvaro Díaz", "SAYONARA", "album", "2024-06-07", track("KAWA", 150), track("MAMI SIEMPRE SABE", 190))
}

// A song downloaded alone joins the album the library has, with the spelling and
// the year of the songs that are already there.
func TestLooseSongJoinsTheAlbumOfTheLibrary(t *testing.T) {
	lib := NewLibrary([]Entry{{"Alvaro Diaz", "Alvaro Diaz", "Sayonara", "2023"}}, nil)
	got := decide(t, sayonara(), lib, Song{Title: "Álvaro Díaz - Mami Siempre Sabe (Visualizer)", Artist: "Alvaro Diaz", Duration: 192})
	want := id3.Tags{Artist: "Alvaro Diaz", AlbumArtist: "Alvaro Diaz", Album: "Sayonara", Track: "2/2", Year: "2023"}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// The search may show nothing but the single.
func TestAlbumOfTheLibraryIsAskedWhenTheSearchMissesIt(t *testing.T) {
	cat := sayonara()
	cat.albums[1].Tracks.Data[1].Title = "MAMI SIEMPRE SABE - album cut"
	lib := NewLibrary([]Entry{{"Álvaro Díaz", "Álvaro Díaz", "SAYONARA", "2024"}}, nil)
	got := decide(t, cat, lib, Song{Title: "MAMI SIEMPRE SABE album cut", Artist: "Álvaro Díaz", Duration: 190})
	if got.Album != "SAYONARA" || got.Track != "2/2" {
		t.Errorf("got %+v", got)
	}
}

func TestRealAlbumIsPreferred(t *testing.T) {
	cat := new(shelf).
		add(1, "Band", "Song", "single", "2019-01-01", track("Song", 200)).
		add(2, "Band", "Greatest Hits", "album", "2018-01-01", track("Song", 200)).
		add(3, "Band", "Real", "album", "2020-03-04", track("Other", 100), track("Song", 200)).
		add(4, "Band", "Real (Live)", "album", "2017-01-01", track("Song (Live)", 200)).
		add(5, "Someone else", "Cover", "album", "2010-01-01", track("Song", 200))
	got := decide(t, cat, NewLibrary(nil, nil), Song{Title: "Band - Song (Official Video)", Artist: "BandVEVO", Duration: 201})
	if want := (id3.Tags{Artist: "Band", AlbumArtist: "Band", Album: "Real", Track: "2/2", Year: "2020"}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestOneNamePerArtist(t *testing.T) {
	lib := NewLibrary([]Entry{
		{"Bad Bunny", "Bad Bunny", "X", "2020"}, {"CA7RIEL & Paco Amoroso", "CA7RIEL & Paco Amoroso", "Y", "2024"},
		{"Tyler, The Creator", "Tyler, The Creator", "Z", "2017"},
	}, map[string]string{"bhaviboi": "Bhavi"})
	for _, c := range []struct{ title, artist, want string }{
		{"Unlisted", "Bad Bunny - Topic", "Bad Bunny"},
		{"Unlisted", "BAD BUNNY Oficial", "Bad Bunny"},
		{"Bad Bunny x Feid - Unlisted", "Some Channel", "Bad Bunny"},
		{"Unlisted - Bad Bunny", "Some Channel", "Bad Bunny"},
		{"Ca7riel & Paco Amoroso - Unlisted", "Some Channel", "CA7RIEL & Paco Amoroso"},
		{"Unlisted", "Tyler, The Creator, Kali Uchis", "Tyler, The Creator"},
		{"Unlisted", "bhaviboi", "Bhavi"},
		{"Unlisted", "New Name, Second Person", "New Name"},
	} {
		got := decide(t, new(shelf), lib, Song{Title: c.title, Artist: c.artist, Duration: 100})
		if got.Artist != c.want || got.AlbumArtist != c.want || got.Album != "Unlisted" {
			t.Errorf("%q by %q = %+v, want %s", c.title, c.artist, got, c.want)
		}
	}
}

// The playlist is proof of the album, with or without the catalogue, and every
// song of it must agree on what keeps an album in one piece.
func TestAlbumPlaylistIsOneAlbum(t *testing.T) {
	cat := new(shelf).add(7, "Travis Scott", "ASTROWORLD", "album", "2018-08-03", track("STARGAZING", 270), track("CAROUSEL", 180))
	songs := []Song{
		{Title: "CAROUSEL", Artist: "Travis Scott", Duration: 180, Album: &catalog.Album{Name: "ASTROWORLD", Artist: "Travis Scott", Track: 9, Total: 17}},
		{Title: "A hidden one", Artist: "Travis Scott, Drake", Duration: 99, Tags: id3.Tags{Year: "2021"},
			Album: &catalog.Album{Name: "ASTROWORLD", Artist: "Travis Scott", Track: 3, Total: 17}},
	}
	for name, c := range map[string]struct {
		cat    Catalogue
		year   string
		tracks []string
	}{"found": {cat, "2018", []string{"2/2", "3/17"}}, "not listed": {new(shelf), "2021", []string{"9/17", "3/17"}}, "no catalogue": {nil, "2021", []string{"9/17", "3/17"}}} {
		lib := NewLibrary(nil, nil)
		for _, i := range []int{1, 0} {
			got := decide(t, c.cat, lib, songs[i])
			want := id3.Tags{Artist: "Travis Scott", AlbumArtist: "Travis Scott", Album: "ASTROWORLD", Track: c.tracks[i], Year: c.year}
			if got != want {
				t.Errorf("%s: got %+v, want %+v", name, got, want)
			}
			lib.Remember(Entry{got.Artist, got.AlbumArtist, got.Album, got.Year})
		}
	}
}

func TestUnlistedSongIsASingleAndNeverUnknown(t *testing.T) {
	got := decide(t, new(shelf), NewLibrary(nil, nil), Song{Title: "Somebody - My Demo [HD] (Official Video)", Artist: "chan", Duration: 100})
	if got.Artist != "Somebody" || got.Album != "My Demo" {
		t.Errorf("got %+v", got)
	}
}

func TestRemixAndLiveAreNotTheOriginal(t *testing.T) {
	cat := new(shelf).add(1, "Band", "Real", "album", "2020-01-01", track("Song", 200))
	for _, title := range []string{"Band - Song (Remix)", "Band - Song (En Vivo)"} {
		if got := decide(t, cat, NewLibrary(nil, nil), Song{Title: title, Artist: "Band", Duration: 200}); got.Album == "Real" {
			t.Errorf("%q went into the album of the original", title)
		}
	}
}

// An album without a year would be split by a song that has one.
func TestAlbumWithoutYearStaysWithoutIt(t *testing.T) {
	lib := NewLibrary([]Entry{{"Álvaro Díaz", "Álvaro Díaz", "SAYONARA", ""}}, nil)
	got := decide(t, sayonara(), lib, Song{Title: "KAWA", Artist: "Álvaro Díaz", Duration: 150, Tags: id3.Tags{Year: "2025"}})
	if got.Album != "SAYONARA" || got.Year != id3.NoYear {
		t.Errorf("got %+v", got)
	}
}

func TestUnansweredLookupIsAnError(t *testing.T) {
	cat := &shelf{err: errors.New("offline")}
	for _, s := range []Song{{Title: "A - B", Artist: "A"}, {Title: "B", Artist: "A", Album: &catalog.Album{Name: "X", Artist: "A"}}} {
		if _, err := Decide(context.Background(), cat, NewLibrary(nil, nil), s); err == nil {
			t.Errorf("%+v: no error", s)
		}
	}
}

// Nothing a title may hold can stop the worker.
func TestStrangeTitles(t *testing.T) {
	lib := NewLibrary([]Entry{{"A", "A", "B", ""}, {"Bad Bunny", "Bad Bunny", "C", ""}}, nil)
	for _, title := range []string{"", " ", "-", " - ", "|", "()", "(((", "A - ", " - A", "🎵", "ft. x", "1.", "\x00", "\xff\xfe", "a - b - c - d"} {
		for _, artist := range []string{"", ",", "&", " x ", "A", "BadBunnyFan", "[Unknown Artist]"} {
			_, _ = Decide(context.Background(), sayonara(), lib, Song{Title: title, Artist: artist, Duration: 1})
		}
	}
}
