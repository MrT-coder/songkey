// Package id3 reads and rewrites the few tags of an mp3 file that decide how a
// music library groups it.
package id3

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf16"
)

// Tags are the fields this package knows. Link is read-only: it is where yt-dlp
// leaves the address a song came from.
type Tags struct {
	Title, Artist, Album, AlbumArtist, Track, Year string
	Link                                           string
}

// NoYear as the Year given to Write removes the date of a file.
const NoYear = "-"

// TempPattern matches the files Write works on until they are complete.
const TempPattern = ".songkey-*.tmp"

// maxTag bounds how much is read into memory: a cover is well under this.
const maxTag = 32 << 20

// dateFrames all say when a song was released. They are replaced together,
// because a library splits an album whose songs disagree on the date.
var dateFrames = map[string]bool{
	"TYER": true, "TDAT": true, "TIME": true, "TRDA": true,
	"TDRC": true, "TDRL": true, "TDOR": true, "TORY": true,
}

type frame struct {
	id  string
	raw []byte // header included
}

type header struct {
	version, revision byte
	frames            []frame
	// end is where the audio starts.
	end int64
}

// Read returns the tags of the file at path.
func Read(path string) (Tags, error) {
	f, err := os.Open(path)
	if err != nil {
		return Tags{}, err
	}
	defer f.Close()
	h, err := parse(f)
	if err != nil {
		return Tags{}, err
	}
	return h.tags(), nil
}

// Write sets the non-empty fields of t in the file at path. Audio and every
// other frame are kept byte for byte, and so are the owner and the permissions.
//
// The new file is complete and on disk before it takes the place of the old one,
// so a power cut leaves one or the other, never half of each.
func Write(path string, t Tags) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	old, err := parse(src)
	if err != nil {
		return err
	}
	tag := old.with(t)

	tmp, err := os.CreateTemp(filepath.Dir(path), TempPattern)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // fails, as it should, once it was renamed
	defer tmp.Close()
	if _, err := tmp.Write(tag); err != nil {
		return err
	}
	if _, err := src.Seek(old.end, io.SeekStart); err != nil {
		return err
	}
	n, err := io.Copy(tmp, src)
	if err != nil {
		return err
	}
	if n != info.Size()-old.end {
		return errors.New("the file changed while it was being read")
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if err := keepOwner(tmp, info); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Someone else may have replaced it meanwhile; theirs is newer.
	now, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(now, info) || now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		return errors.New("the file changed while it was being read")
	}
	return os.Rename(tmp.Name(), path)
}

// parse reads the tag at the start of r. A file without one gets an empty tag.
func parse(r io.ReaderAt) (header, error) {
	head := make([]byte, 10)
	n, err := r.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return header{}, err
	}
	if n < 10 || !bytes.Equal(head[:3], []byte("ID3")) {
		if n < 2 || head[0] != 0xFF || head[1]&0xE0 != 0xE0 {
			return header{}, errors.New("not an mp3 file")
		}
		return header{version: 3}, nil
	}
	h := header{version: head[3], revision: head[4]}
	if (h.version != 3 && h.version != 4) || head[5] != 0 {
		return header{}, fmt.Errorf("unsupported tag: version 2.%d, flags %#x", head[3], head[5])
	}
	size := syncsafe(head[6:10])
	if size > maxTag {
		return header{}, errors.New("the tag is too big")
	}
	h.end = 10 + int64(size)
	data := make([]byte, size)
	if _, err := r.ReadAt(data, 10); err != nil && !(err == io.EOF && size == 0) {
		return header{}, fmt.Errorf("reading the tag: %w", err)
	}
	at := 0
	for at+10 <= len(data) && data[at] != 0 {
		n := int(binary.BigEndian.Uint32(data[at+4 : at+8]))
		if h.version == 4 {
			n = syncsafe(data[at+4 : at+8])
		}
		stop := at + 10 + n
		if n < 0 || stop > len(data) {
			return header{}, errors.New("the tag is damaged")
		}
		h.frames = append(h.frames, frame{string(data[at : at+4]), data[at:stop]})
		at = stop
	}
	if len(bytes.Trim(data[at:], "\x00")) > 0 {
		return header{}, errors.New("the tag is damaged")
	}
	return h, nil
}

func (h header) tags() Tags {
	var t Tags
	into := map[string]*string{"TIT2": &t.Title, "TPE1": &t.Artist, "TALB": &t.Album,
		"TPE2": &t.AlbumArtist, "TRCK": &t.Track, "TYER": &t.Year, "TDRC": &t.Year}
	for _, f := range h.frames {
		body := f.raw[10:]
		if dst := into[f.id]; dst != nil && *dst == "" {
			*dst = first(decode(body))
		}
		if f.id == "TXXX" {
			name, value, _ := bytes.Cut([]byte(decode(body)), []byte{0})
			switch {
			case string(name) == "purl", string(name) == "comment" && t.Link == "":
				t.Link = first(string(value))
			}
		}
	}
	if len(t.Year) > 4 {
		t.Year = t.Year[:4]
	}
	return t
}

// with returns the whole tag with the fields of t in place of what it had.
func (h header) with(t Tags) []byte {
	drop := map[string]bool{}
	var added []byte
	set := func(id, value string) {
		if value != "" {
			drop[id] = true
			added = append(added, h.text(id, value)...)
		}
	}
	set("TIT2", t.Title)
	set("TPE1", t.Artist)
	set("TALB", t.Album)
	set("TPE2", t.AlbumArtist)
	set("TRCK", t.Track)
	if t.Year != "" {
		for id := range dateFrames {
			drop[id] = true
		}
		switch {
		case t.Year == NoYear:
		case h.version == 4:
			set("TDRC", t.Year)
		default:
			set("TYER", t.Year)
		}
	}
	var body []byte
	for _, f := range h.frames {
		if !drop[f.id] {
			body = append(body, f.raw...)
		}
	}
	body = append(append(body, added...), make([]byte, 1024)...)
	out := append([]byte{'I', 'D', '3', h.version, h.revision, 0}, toSyncsafe(len(body))...)
	return append(out, body...)
}

func (h header) text(id, value string) []byte {
	body, size := append([]byte{3}, value...), []byte(nil)
	if h.version == 4 {
		size = toSyncsafe(len(body))
	} else { // 2.3 has no UTF-8
		body = []byte{1, 0xFF, 0xFE}
		for _, u := range utf16.Encode([]rune(value)) {
			body = binary.LittleEndian.AppendUint16(body, u)
		}
		size = binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	}
	return append(append(append([]byte(id), size...), 0, 0), body...)
}

// decode turns a text frame into UTF-8. Parts stay separated by a zero byte.
func decode(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	enc, b := b[0], b[1:]
	switch enc {
	case 1, 2:
		var order binary.ByteOrder = binary.BigEndian
		if enc == 1 {
			order = binary.LittleEndian
		}
		units := make([]uint16, 0, len(b)/2)
		for ; len(b) >= 2; b = b[2:] {
			u := order.Uint16(b)
			switch u { // every part may begin with its own byte order mark
			case 0xFEFF:
				continue
			case 0xFFFE:
				if order == binary.ByteOrder(binary.LittleEndian) {
					order = binary.BigEndian
				} else {
					order = binary.LittleEndian
				}
				continue
			}
			units = append(units, u)
		}
		return string(utf16.Decode(units))
	case 3:
		return string(b)
	}
	runes := make([]rune, len(b)) // Latin-1
	for i, c := range b {
		runes[i] = rune(c)
	}
	return string(runes)
}

func first(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return s[:i]
		}
	}
	return s
}

func syncsafe(b []byte) int {
	return int(b[0]&127)<<21 | int(b[1]&127)<<14 | int(b[2]&127)<<7 | int(b[3]&127)
}

func toSyncsafe(n int) []byte {
	return []byte{byte(n >> 21 & 127), byte(n >> 14 & 127), byte(n >> 7 & 127), byte(n & 127)}
}
