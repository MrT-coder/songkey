package id3

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

var audio = append([]byte{0xFF, 0xFB, 0x90, 0x64}, bytes.Repeat([]byte{7, 0, 9}, 5000)...)

// sample writes an mp3 with the given frames and returns its path.
func sample(t *testing.T, version byte, frames ...[]byte) string {
	t.Helper()
	body := append(bytes.Join(frames, nil), make([]byte, 50)...)
	data := append([]byte{'I', 'D', '3', version, 0, 0}, toSyncsafe(len(body))...)
	data = append(append(data, body...), audio...)
	path := filepath.Join(t.TempDir(), "song.mp3")
	if err := os.WriteFile(path, data, 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWriteChangesOnlyTheGivenTags(t *testing.T) {
	for _, version := range []byte{3, 4} {
		h := header{version: version}
		cover := append([]byte("APIC\x00\x00\x00\x05\x00\x00"), 1, 0xFF, 0, 3, 0xFE)
		link := h.text("TXXX", "purl\x00https://www.youtube.com/watch?v=ba_3_Dg_hCw")
		path := sample(t, version, h.text("TIT2", "Pasión ｜ 111"), h.text("TPE1", "bhaviboi"), cover,
			h.text("TYER", "2024"), h.text("TDRC", "2024-05-17"), link)

		want := Tags{Artist: "Bhavi", Album: "CINEMA ☆ 🎵", AlbumArtist: "Bhavi", Track: "8/17", Year: "2023"}
		if err := Write(path, want); err != nil {
			t.Fatalf("v2.%d: %v", version, err)
		}
		got, err := Read(path)
		if err != nil {
			t.Fatal(err)
		}
		want.Title, want.Link = "Pasión ｜ 111", "https://www.youtube.com/watch?v=ba_3_Dg_hCw"
		if got != want {
			t.Errorf("v2.%d: read %+v, want %+v", version, got, want)
		}
		data, _ := os.ReadFile(path)
		if !bytes.HasSuffix(data, audio) || bytes.Count(data, audio[:20]) != 1 {
			t.Errorf("v2.%d: the audio changed", version)
		}
		if !bytes.Contains(data, cover) || !bytes.Contains(data, link) {
			t.Errorf("v2.%d: another frame changed", version)
		}
		if bytes.Contains(data, []byte("2024-05-17")) {
			t.Errorf("v2.%d: the old date is still there", version)
		}
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
			t.Errorf("permissions = %v, want 0640", info.Mode().Perm())
		}
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".songkey-*")); len(left) > 0 {
			t.Errorf("temporary files left: %v", left)
		}
	}
}

func TestWriteKeepsWhatIsNotGiven(t *testing.T) {
	h := header{version: 3}
	path := sample(t, 3, h.text("TALB", "Old"), h.text("TRCK", "4"), h.text("TYER", "1999"))
	if err := Write(path, Tags{Artist: "A"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := Read(path); got != (Tags{Artist: "A", Album: "Old", Track: "4", Year: "1999"}) {
		t.Errorf("got %+v", got)
	}
}

func TestNoYearRemovesEveryDate(t *testing.T) {
	h := header{version: 4}
	path := sample(t, 4, h.text("TALB", "Old"), h.text("TDRC", "2024-05-17"), h.text("TDRL", "2024"))
	if err := Write(path, Tags{Year: NoYear}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if got, _ := Read(path); got != (Tags{Album: "Old"}) || bytes.Contains(data, []byte("2024")) {
		t.Errorf("got %+v", got)
	}
}

func TestWriteAddsATagToAFileWithoutOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bare.mp3")
	if err := os.WriteFile(path, audio, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, Tags{Album: "X"}); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	data, _ := os.ReadFile(path)
	if err != nil || got.Album != "X" || !bytes.HasSuffix(data, audio) {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Whatever cannot be understood completely is left exactly as it was.
func TestWriteRefusesWhatItCannotRead(t *testing.T) {
	h := header{version: 3}
	good, _ := os.ReadFile(sample(t, 3, h.text("TIT2", "x")))
	flagged := append([]byte(nil), good...)
	flagged[5] = 0x80
	old := append([]byte(nil), good...)
	old[3] = 2
	long := append([]byte(nil), good...)
	long[10+6] = 0xFF // the first frame claims to be bigger than the tag
	for name, data := range map[string][]byte{
		"unsynchronised": flagged, "version 2.2": old, "broken frame": long,
		"cut short": good[:30], "not audio": []byte("hello, world"), "empty": nil,
	} {
		path := filepath.Join(t.TempDir(), "bad.mp3")
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Write(path, Tags{Album: "X"}); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(after, data) {
			t.Errorf("%s: the file changed", name)
		}
	}
}
