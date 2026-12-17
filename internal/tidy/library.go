package tidy

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/MrT-coder/songkey/internal/catalog"
)

// Various is how players recognise an album shared by many artists.
const Various = "Various Artists"

// Entry is what the library says about one song.
type Entry struct {
	Artist, AlbumArtist, Album, Year string
}

type albumKey struct{ artist, album string }

type libraryAlbum struct {
	artist, name, year string
	songs              int
}

// Library knows how the collection already spells its artists and albums, so a
// new song is written the same way and lands next to the others.
type Library struct {
	artists map[string]string
	votes   map[string]int
	albums  map[albumKey]*libraryAlbum
	order   []*libraryAlbum
	aliases map[string]string
}

// NewLibrary builds a Library. aliases maps names an artist also goes by to the
// one to use.
func NewLibrary(entries []Entry, aliases map[string]string) *Library {
	l := &Library{artists: map[string]string{}, votes: map[string]int{},
		albums: map[albumKey]*libraryAlbum{}, aliases: map[string]string{}}
	for from, to := range aliases {
		l.aliases[catalog.Fold(from)] = to
	}
	spelled := map[string]map[string]int{}
	count := func(name string) {
		key := catalog.Fold(name)
		if unknown(name) {
			return
		}
		if spelled[key] == nil {
			spelled[key] = map[string]int{}
		}
		spelled[key][name]++
		if n := spelled[key][name]; n > l.votes[key] {
			l.votes[key], l.artists[key] = n, name
		}
	}
	for _, e := range entries {
		// The artist of a song may still be a list of everyone involved; that of
		// the album is one name.
		count(e.AlbumArtist)
		l.remember(e)
	}
	return l
}

// Remember adds a song just written, before the library itself lists it. The
// songs of one album arrive together and must agree.
func (l *Library) Remember(e Entry) {
	if key := catalog.Fold(e.AlbumArtist); !unknown(e.AlbumArtist) && l.artists[key] == "" {
		l.artists[key] = e.AlbumArtist
	}
	l.remember(e)
}

func (l *Library) remember(e Entry) {
	if unknown(e.Album) || unknown(e.AlbumArtist) {
		return
	}
	key := albumKey{catalog.Fold(e.AlbumArtist), catalog.Fold(e.Album)}
	a := l.albums[key]
	if a == nil {
		a = &libraryAlbum{artist: e.AlbumArtist, name: e.Album, year: e.Year}
		l.albums[key] = a
		l.order = append(l.order, a)
	}
	if a.year == "" {
		a.year = e.Year
	}
	a.songs++
}

// unknown recognises what players show for a missing tag.
func unknown(name string) bool {
	name = strings.TrimSpace(name)
	return name == "" || strings.HasPrefix(name, "[Unknown ")
}

// artist returns the spelling to use for a name and whether it is a known one.
func (l *Library) artist(name string) (string, bool) {
	key := catalog.Fold(name)
	if to, ok := l.aliases[key]; ok {
		return to, true
	}
	if known, ok := l.artists[key]; ok {
		return known, true
	}
	return strings.TrimSpace(name), false
}

// album finds an album of the library, also when it is there under the name of
// another edition: "Bad" and "Bad (Remastered)" are one album.
func (l *Library) album(artist, name string) (*libraryAlbum, bool) {
	who := catalog.Fold(artist)
	if a, ok := l.albums[albumKey{who, catalog.Fold(name)}]; ok {
		return a, true
	}
	for _, a := range l.order {
		if catalog.Fold(a.artist) == who && sameAlbum(a.name, name) {
			return a, true
		}
	}
	return nil, false
}

// startOf returns the artist of the library whose name a channel begins with, as
// "bhaviboi" does. It is a guess, to be confirmed by the catalogue.
func (l *Library) startOf(channel string) string {
	squash := func(s string) string { return strings.ReplaceAll(catalog.Fold(s), " ", "") }
	best, size, c := "", 4, squash(channel)
	for _, name := range l.artists {
		if s := squash(name); len(s) > size && s != c && strings.HasPrefix(c, s) {
			best, size = name, len(s)
		}
	}
	return best
}

// named returns the album of an artist that a text mentions.
func (l *Library) named(artist, text, except string) (*libraryAlbum, bool) {
	text = " " + catalog.Fold(plain(text)) + " "
	for _, a := range l.of(artist) {
		name := catalog.Fold(a.name)
		if utf8.RuneCountInString(name) > 3 && name != catalog.Fold(except) && strings.Contains(text, " "+name+" ") {
			return a, true
		}
	}
	return nil, false
}

// of lists the albums of an artist, the fullest first.
func (l *Library) of(artist string) []*libraryAlbum {
	var out []*libraryAlbum
	for _, a := range l.order {
		if catalog.Fold(a.artist) == catalog.Fold(artist) {
			at := len(out)
			for at > 0 && out[at-1].songs < a.songs {
				at--
			}
			out = append(out[:at], append([]*libraryAlbum{a}, out[at:]...)...)
		}
	}
	return out
}

var editionPattern = regexp.MustCompile(`(?i)\s*[\(\[][^\)\]]*\b(deluxe|edition|edici[oó]n|remaster(ed)?|expanded)\b[^\)\]]*[\)\]].*$|\s*(\([^)]*\)|\[[^\]]*\]|\+)\s*$`)

// sameAlbum compares two album names without what marks an edition.
func sameAlbum(a, b string) bool {
	if catalog.Fold(a) == catalog.Fold(b) {
		return true
	}
	if livePattern.MatchString(a) != livePattern.MatchString(b) {
		return false
	}
	base := func(s string) string { return catalog.Fold(editionPattern.ReplaceAllString(s, "")) }
	return base(a) != "" && base(a) == base(b)
}
