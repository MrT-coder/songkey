package tidy

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/MrT-coder/songkey/internal/catalog"
)

var (
	livePattern  = regexp.MustCompile(`(?i)\b(live|en vivo|vivo|dvd|unplugged|session|sesi[oó]n|sessions|tiny desk|colors show)\b`)
	remixPattern = regexp.MustCompile(`(?i)\b(remix|rmx|mix|edit|sped up|slowed|instrumental|karaoke|acoustic|ac[uú]stic[oa]|demo)\b`)

	bracketPattern = regexp.MustCompile(`\s*[\(\[]([^\)\]]*)[\)\]]`)
	// Brackets that say how it was published, not which song it is.
	noisePattern = regexp.MustCompile(`(?i)\b(official|oficial|video|videoclip|audio|visuali[sz]er|visualizador|lyrics?|letra|hd|hq|4k|remaster(ed|izado)?|explicit|mv|music|prod|album version|upscaled|sub)\b`)
	featPattern  = regexp.MustCompile(`(?i)^\s*(ft|feat|featuring|con|with|w/)\b`)
	// The same without brackets, up to the end of the title.
	tailPattern = regexp.MustCompile(`(?i)\s+(ft|feat|featuring)\b\.?\s.*$|\s*[-–—]?\s*\b(official|oficial)\s+(music\s+|lyric\s+)?(video|audio|visualizer)\b.*$|\s+(video|audio)\s+oficial\b.*$|\s+(hd|hq|4k)$`)
	// A live take is told apart by livePattern; here only the name matters.
	venuePattern = regexp.MustCompile(`(?i)\s+(live|en vivo)\s+(at|from|en|in|desde)\b.*$`)

	splitPattern = regexp.MustCompile(`\s+(?:[-–—]|=)\s+|\s*–\s*`)
	numberedPart = regexp.MustCompile(`^\s*\d{1,2}\s*(?:[-–—.]\s|\.-)\s*`)
	// What separates the names of people who share a song.
	withPattern = regexp.MustCompile(`(?i)\s*(?:,|&|\s+x\s+|\s+y\s+|\s+(?:ft|feat|featuring|con|with)\b\.?)\s*`)

	channelPattern = regexp.MustCompile(`(?i)\s*-\s*topic$|vevo$|\s+(official|oficial|music|tv|channel)$|^(official|oficial)\s+|\.oficial$`)
)

// plain folds the full-width forms yt-dlp uses for characters a file name
// cannot hold.
func plain(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E:
			return r - 0xFEE0
		case r == '⧸':
			return '/'
		}
		return r
	}, s))
}

// cleanTitle drops what an upload adds to the name of a song. What tells one
// recording from another, such as a remix, stays.
func cleanTitle(title string) string {
	t := plain(title)
	if i := strings.Index(t, "|"); i > 0 {
		t = t[:i]
	}
	t = bracketPattern.ReplaceAllStringFunc(t, func(part string) string {
		inside := strings.Trim(part, " ()[]")
		if featPattern.MatchString(inside) || noisePattern.MatchString(inside) && !remixPattern.MatchString(inside) {
			return ""
		}
		return part
	})
	t = tailPattern.ReplaceAllString(t, "")
	t = strings.Trim(strings.Join(strings.Fields(t), " "), ` -–"“”`)
	if t == "" {
		return plain(title)
	}
	return t
}

// cleanChannel turns the name of a channel into that of its artist, as far as
// the name itself allows.
func cleanChannel(name string) string {
	name = plain(name)
	for {
		short := strings.TrimSpace(channelPattern.ReplaceAllString(name, ""))
		if short == name || short == "" {
			return name
		}
		name = short
	}
}

// reading is one way to understand an upload: who sings and what.
type reading struct {
	artist, title string
	// guess marks an artist nobody named, which needs stronger proof.
	guess bool
}

// readings lists the ways to understand the title of an upload, likeliest first.
func (l *Library) readings(title, channel string) []reading {
	who := l.leadOfList(cleanChannel(channel))
	t := numberedPart.ReplaceAllString(plain(title), "")
	var out []reading
	add := func(artist, song string) {
		r := reading{artist: strings.TrimSpace(artist), title: cleanTitle(numberedPart.ReplaceAllString(song, ""))}
		if r.artist == "" || r.title == "" {
			return
		}
		for _, have := range out {
			if have == r {
				return
			}
		}
		out = append(out, r)
	}
	if at := splitPattern.FindStringIndex(t); at != nil && at[0] > 0 && at[1] < len(t) {
		left, right := t[:at[0]], t[at[1]:]
		people := strings.TrimSpace(bracketPattern.ReplaceAllString(left, ""))
		// "Song - Artist" is rarer, and only believed when the artist is known.
		other := strings.TrimSpace(bracketPattern.ReplaceAllString(strings.SplitN(right, "|", 2)[0], ""))
		if name, known := l.artist(l.lead(other)); known && !l.knows(people) {
			add(name, left)
		} else if catalog.Fold(l.lead(other)) == catalog.Fold(who) && who != "" {
			add(who, left)
		}
		add(people, right)
		if who != "" && strings.HasPrefix(catalog.Fold(people)+" ", catalog.Fold(who)+" ") {
			add(who, right) // the channel shows where the first name ends
		}
		add(l.lead(people), right)
		if who != "" && l.knows(who) {
			add(who, right)
		}
	}
	add(who, t)
	if g, song := l.startOf(who), cleanTitle(t); g != "" && song != "" {
		out = append(out, reading{artist: g, title: song, guess: true})
	}
	return out
}

// leadOfList is lead for a name that is either one act or a list with commas,
// so an act such as "Wisin & Yandel" is kept whole.
func (l *Library) leadOfList(names string) string {
	if first, _, cut := strings.Cut(names, ", "); cut && l.lead(names) != names {
		if who := l.lead(names); strings.HasPrefix(catalog.Fold(who), catalog.Fold(first)) {
			return who
		}
		return first
	}
	if name, known := l.artist(names); known {
		return name
	}
	first, _, _ := strings.Cut(names, " / ")
	return first
}

func (l *Library) knows(people string) bool {
	_, known := l.artist(l.lead(people))
	return known
}

// lead returns the first of the people a song is credited to. Names the library
// knows are kept whole, so "CA7RIEL & Paco Amoroso" is not cut in half.
func (l *Library) lead(people string) string {
	people = plain(people)
	if name, known := l.artist(people); known {
		return name
	}
	cuts := withPattern.FindAllStringIndex(people, -1)
	for i := len(cuts) - 1; i >= 0; i-- {
		if name, known := l.artist(people[:cuts[i][0]]); known {
			return name
		}
	}
	for _, cut := range cuts {
		rest := people[cut[1]:]
		// "Tyler, The Creator" is one person.
		if cut[0] > 0 && !strings.HasPrefix(strings.ToLower(rest), "the ") {
			return strings.TrimSpace(people[:cut[0]])
		}
	}
	return people
}

// sameSong reports whether a catalogue title names the song of a cleaned title.
// near says that the durations agree, which allows for small differences.
func sameSong(mine, theirs string, near bool) bool {
	a, b := catalog.Fold(cleanTitle(mine)), catalog.Fold(cleanTitle(theirs))
	if a == b {
		return a != ""
	}
	bare := func(s string) string {
		return catalog.Fold(venuePattern.ReplaceAllString(bracketPattern.ReplaceAllString(cleanTitle(s), ""), ""))
	}
	if !near {
		// The upload may carry a remark of its own, such as "(Rawalizer)".
		return b != "" && bare(mine) == b
	}
	if x, y := bare(mine), bare(theirs); x != "" && x == y {
		return true
	}
	return numbers(a) == numbers(b) && closeTo(a, b)
}

var numberPattern = regexp.MustCompile(`\b(\d+|i{1,3}|iv|v|vi{1,3})\b`)

// numbers keeps "Interludio I" apart from "Interludio II".
func numbers(folded string) string {
	return strings.Join(numberPattern.FindAllString(folded, -1), " ")
}

// closeTo allows one difference in every eight letters.
func closeTo(a, b string) bool {
	x, y := []rune(a), []rune(b)
	limit := max(len(x), len(y)) / 8
	if limit == 0 || len(x)-len(y) > limit || len(y)-len(x) > limit {
		return false
	}
	row := make([]int, len(y)+1)
	for j := range row {
		row[j] = j
	}
	for i, r := range x {
		diagonal := row[0]
		row[0] = i + 1
		for j, q := range y {
			cost := diagonal
			if r != q {
				cost++
			}
			diagonal = row[j+1]
			row[j+1] = min(cost, row[j]+1, row[j+1]+1)
		}
	}
	return row[len(y)] <= limit
}

// mentions reports whether a title contains the whole name of a song.
func mentions(title, song string) bool {
	song = catalog.Fold(bracketPattern.ReplaceAllString(cleanTitle(song), ""))
	return utf8.RuneCountInString(song) > 3 &&
		strings.Contains(" "+catalog.Fold(plain(title))+" ", " "+song+" ")
}
