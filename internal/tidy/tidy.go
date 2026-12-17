// Package tidy decides which artist, album, track number and year a downloaded
// song belongs to.
//
// YouTube names the channel instead of the artist, or everyone who wrote the
// song, and gives a video no album at all. A library groups by those tags, so
// left alone they turn one artist into many and one album into pieces.
package tidy

import (
	"context"
	"fmt"
	"strings"

	"github.com/MrT-coder/songkey/internal/catalog"
	"github.com/MrT-coder/songkey/internal/deezer"
	"github.com/MrT-coder/songkey/internal/id3"
)

// Catalogue is where real albums are looked up.
type Catalogue interface {
	Search(ctx context.Context, query string) ([]deezer.Track, error)
	SearchAlbums(ctx context.Context, query string) ([]deezer.Album, error)
	Album(ctx context.Context, id int64) (deezer.Album, error)
}

// Song is a download to tidy.
type Song struct {
	// Title and Artist are what YouTube reports: the artist is often a channel.
	Title, Artist string
	Duration      int // seconds, 0 when unknown
	// Tags are the ones its file has.
	Tags id3.Tags
	// Album is set when it came with a playlist that is an album.
	Album *catalog.Album
	// Playlist is the title of any other playlist it came with, which may name
	// an album.
	Playlist string
}

// Decide returns the tags a song should have. Without a catalogue it uses only
// what YouTube and the library say. An error means the catalogue could not be
// asked, never that it does not have the song.
func Decide(ctx context.Context, cat Catalogue, lib *Library, s Song) (id3.Tags, error) {
	d := decider{ctx: ctx, cat: cat, lib: lib, song: s}
	title, channel := s.Title, s.Artist
	if s.Tags.Title != "" {
		title = s.Tags.Title
	}
	if channel == "" {
		channel = s.Tags.Artist
	}
	d.title = title
	if !unknown(s.Tags.Album) && s.Tags.Artist != "" {
		// Music uploads name their artist: the one of the album when it is there,
		// or else the first of the people credited.
		who := s.Tags.AlbumArtist
		if unknown(who) || who == Various {
			who = s.Tags.Artist
		}
		d.readings = append(d.readings, reading{artist: lib.leadOfList(plain(who)), title: cleanTitle(title)})
	}
	for _, r := range lib.readings(title, channel) {
		if len(d.readings) == 0 || d.readings[0] != r {
			d.readings = append(d.readings, r)
		}
	}
	if len(d.readings) == 0 {
		d.readings = []reading{{artist: "", title: cleanTitle(title)}}
	}

	if s.Album != nil && s.Album.Name != "" {
		return d.fromAlbum(s.Album)
	}
	if cat != nil {
		tags, ok, err := d.fromCatalogue()
		if ok || err != nil {
			return tags, err
		}
	}
	return d.alone(), nil
}

type decider struct {
	ctx      context.Context
	cat      Catalogue
	lib      *Library
	song     Song
	title    string
	readings []reading
}

// near reports whether a duration is that of the song, give or take the silence
// an upload adds.
func (d *decider) near(seconds, slack int) bool {
	diff := seconds - d.song.Duration
	return d.song.Duration > 0 && seconds > 0 && diff <= slack && -diff <= slack
}

// place writes a song into an album, the way the library spells it.
func (d *decider) place(artist, albumArtist, album, year string, track, total int) id3.Tags {
	who, _ := d.lib.artist(albumArtist)
	t := id3.Tags{AlbumArtist: who, Album: album, Year: year}
	t.Artist, _ = d.lib.artist(artist)
	if have, ok := d.lib.album(who, album); ok {
		t.AlbumArtist, t.Album = have.artist, have.name
		// Every song of an album needs the same year, or the same lack of one.
		if t.Year = have.year; t.Year == "" {
			t.Year = id3.NoYear
		}
	} else if t.Year == "" {
		t.Year = d.song.Tags.Year
	}
	if track > 0 {
		t.Track = fmt.Sprint(track)
		if total >= track {
			t.Track += fmt.Sprintf("/%d", total)
		}
	}
	return t
}

// fromAlbum follows a playlist that is an album. The playlist itself is proof of
// the album, so the catalogue only adds the year and the official order.
func (d *decider) fromAlbum(a *catalog.Album) (id3.Tags, error) {
	artist := d.readings[0].artist
	owner := a.Artist
	if owner == "" {
		owner = artist
	}
	owner = d.lib.lead(owner)
	track, total, year := a.Track, a.Total, ""
	if d.cat != nil && owner != Various {
		found, ok, err := d.findAlbum(owner, a.Name)
		if err != nil {
			return id3.Tags{}, err
		}
		if ok {
			year = yearOf(found)
			if n := d.position(found); n > 0 {
				track, total = n, found.Total
			}
		}
	}
	if artist == "" || d.sameArtist(artist, owner) {
		artist = owner
	}
	return d.place(artist, owner, a.Name, year, track, total), nil
}

// findAlbum looks an album up by its name.
func (d *decider) findAlbum(artist, name string) (deezer.Album, bool, error) {
	list, err := d.cat.SearchAlbums(d.ctx, fmt.Sprintf("artist:%q album:%q", artist, name))
	if err != nil {
		return deezer.Album{}, false, err
	}
	for _, exact := range []bool{true, false} {
		for _, a := range list {
			if !d.sameArtist(a.Artist.Name, artist) || !sameAlbum(a.Title, name) ||
				exact && catalog.Fold(a.Title) != catalog.Fold(name) {
				continue
			}
			full, err := d.cat.Album(d.ctx, a.ID)
			return full, err == nil, err
		}
	}
	return deezer.Album{}, false, nil
}

// sameArtist compares two names, ignoring spaces and following the aliases.
func (d *decider) sameArtist(a, b string) bool {
	a, _ = d.lib.artist(a)
	b, _ = d.lib.artist(b)
	squash := func(s string) string { return strings.ReplaceAll(catalog.Fold(s), " ", "") }
	return squash(a) != "" && squash(a) == squash(b)
}

// sameKind keeps a live take or a remix apart from the original.
func (d *decider) sameKind(track, album string) bool {
	mine := plain(d.title)
	return livePattern.MatchString(mine) == livePattern.MatchString(track+" "+album) &&
		remixPattern.MatchString(mine) == remixPattern.MatchString(track)
}

// position finds the song in an album that is known to have it.
func (d *decider) position(a deezer.Album) int {
	for _, near := range []bool{true, false} {
		for i, t := range a.Tracks.Data {
			if near && !d.near(t.Duration, 8) {
				continue
			}
			for _, r := range d.readings {
				if sameSong(r.title, t.Title, near) {
					return i + 1
				}
			}
		}
	}
	return 0
}

// candidate is an album of the catalogue that has the song.
type candidate struct {
	album    deezer.Album
	artist   string
	position int
	seconds  int
}

// maxAlbums bounds the albums compared for one song.
const maxAlbums = 8

func (d *decider) fromCatalogue() (id3.Tags, bool, error) {
	var found []candidate
	seen := map[int64]bool{}
	for _, r := range d.readings {
		if r.artist == "" {
			continue
		}
		for _, q := range []string{fmt.Sprintf("artist:%q track:%q", r.artist, r.title), r.artist + " " + r.title} {
			tracks, err := d.cat.Search(d.ctx, strings.ReplaceAll(q, `\"`, ""))
			if err != nil {
				return id3.Tags{}, false, err
			}
			for _, t := range tracks {
				if len(found) >= maxAlbums || seen[t.Album.ID] || !d.sameArtist(t.Artist.Name, r.artist) ||
					r.guess && !d.near(t.Duration, 4) || !d.sameKind(t.Title, t.Album.Title) || !sameSong(r.title, t.Title, d.near(t.Duration, 4)) {
					continue
				}
				seen[t.Album.ID] = true
				album, err := d.cat.Album(d.ctx, t.Album.ID)
				if err != nil {
					return id3.Tags{}, false, err
				}
				c := candidate{album: album, artist: t.Artist.Name, seconds: t.Duration}
				for i, at := range album.Tracks.Data {
					if at.ID == t.ID {
						c.position = i + 1
					}
				}
				found = append(found, c)
			}
			if len(found) > 0 {
				break
			}
		}
		if len(found) > 0 {
			break
		}
	}
	best := -1
	for i := range found {
		if best < 0 || d.better(found[i], found[best]) {
			best = i
		}
	}
	// The song may be on an album the library already has, which a search does not
	// always show. A collection is only better than no album at all.
	if best < 0 || !d.owned(found[best].album) {
		seconds := 0
		if best >= 0 {
			seconds = found[best].seconds
		}
		c, ok, err := d.fromOwnAlbums(seconds)
		if err != nil {
			return id3.Tags{}, false, err
		}
		if ok && (best < 0 || found[best].album.Type == "single" || !collection(c.album)) {
			found, best = append(found, c), len(found)
		}
	}
	if best < 0 {
		return id3.Tags{}, false, nil
	}
	c := found[best]
	name := c.album.Title
	if c.album.Type == "single" {
		name = cleanTitle(name)
	}
	return d.place(c.artist, c.album.Artist.Name, name, yearOf(c.album), c.position, c.album.Total), true, nil
}

// fromOwnAlbums looks for the song in the albums of its artist the library has,
// which is how an incomplete album gets the song it lacked. The duration must
// agree, so the title may carry more than the name of the song. seconds is the
// duration of the single it was recognised as, or 0: a video can be longer than
// the song it shows.
func (d *decider) fromOwnAlbums(seconds int) (candidate, bool, error) {
	if livePattern.MatchString(plain(d.title)) || d.song.Duration == 0 {
		return candidate{}, false, nil
	}
	asked := map[string]bool{}
	for _, r := range d.readings {
		who, known := d.lib.artist(d.lib.lead(r.artist))
		if !known || asked[who] {
			continue
		}
		asked[who] = true
		for i, own := range d.lib.of(who) {
			if i == maxAlbums {
				break
			}
			album, ok, err := d.findAlbum(own.artist, own.name)
			if err != nil {
				return candidate{}, false, err
			}
			if !ok || album.Type == "single" {
				continue
			}
			for n, t := range album.Tracks.Data {
				single := seconds > 0 && t.Duration-seconds <= 6 && seconds-t.Duration <= 6
				if d.sameKind(t.Title, "") && (single && sameSong(r.title, t.Title, false) ||
					d.near(t.Duration, 6) && (sameSong(r.title, t.Title, true) || mentions(r.title, t.Title))) {
					return candidate{album: album, artist: t.Artist.Name, position: n + 1, seconds: t.Duration}, true, nil
				}
			}
		}
	}
	return candidate{}, false, nil
}

// better compares two albums that have the song.
func (d *decider) better(a, b candidate) bool {
	x, y := d.merits(a), d.merits(b)
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

// owned reports whether the library has the album.
func (d *decider) owned(a deezer.Album) bool {
	who, _ := d.lib.artist(a.Artist.Name)
	_, ok := d.lib.album(who, a.Title)
	return ok
}

// merits lists what speaks for an album, most important first.
func (d *decider) merits(c candidate) []int {
	yes := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	real := !collection(c.album)
	kind := map[string]int{"album": 2, "ep": 1}[c.album.Type]
	// A playlist or the title of a video often names the album.
	named := false
	if name := catalog.Fold(editionPattern.ReplaceAllString(c.album.Title, "")); len(name) > 2 && c.album.Type != "single" {
		for _, text := range []string{d.song.Playlist, after(d.title, "|")} {
			named = named || strings.Contains(" "+catalog.Fold(text)+" ", " "+name+" ")
		}
	}
	tagged := !unknown(d.song.Tags.Album) && sameAlbum(d.song.Tags.Album, c.album.Title)
	year := 9999
	fmt.Sscanf(yearOf(c.album), "%d", &year)
	return []int{
		yes(d.owned(c.album) && real && kind > 0),
		yes(named),
		yes(tagged && kind > 0),
		yes(real),
		kind,
		yes(d.near(c.seconds, 8)),
		-year,
		-c.album.Total, // the plain edition before the extended ones
	}
}

// collection recognises albums made of songs from other albums.
func collection(a deezer.Album) bool {
	if a.Type == "compile" || a.Type == "compilation" || catalog.Fold(a.Artist.Name) == catalog.Fold(Various) {
		return true
	}
	name := " " + catalog.Fold(a.Title) + " "
	for _, word := range []string{" greatest ", " best of ", " essential ", " highlights ", " hits ", " number ones ",
		" grandes exitos ", " lo mejor ", " anthology ", " antologia ", " collection ", " setlist "} {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

// alone is for a song nobody lists: a single of its own, under one clean name.
func (d *decider) alone() id3.Tags {
	r := d.readings[0]
	for _, other := range d.readings {
		if _, known := d.lib.artist(d.lib.lead(other.artist)); known && !other.guess {
			r = other
			break
		}
	}
	artist := d.lib.leadOfList(r.artist)
	if name := d.lib.lead(artist); d.lib.knows(name) {
		artist = name
	}
	album := d.song.Tags.Album
	if unknown(album) {
		album = r.title
		// "Song (Live, DVD name)" and "Song | Album" say where it belongs.
		_, remarks, _ := strings.Cut(strings.NewReplacer("|", "(", "[", "(").Replace(plain(d.title)), "(")
		if have, ok := d.lib.named(artist, remarks+" "+d.song.Playlist, r.title); ok {
			album = have.name
		}
	}
	return d.place(artist, artist, album, "", 0, 0)
}

func yearOf(a deezer.Album) string {
	if len(a.ReleaseDate) < 4 || strings.HasPrefix(a.ReleaseDate, "0000") {
		return ""
	}
	return a.ReleaseDate[:4]
}

func after(s, sep string) string {
	_, tail, _ := strings.Cut(plain(s), sep)
	return tail
}
