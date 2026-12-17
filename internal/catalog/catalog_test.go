package catalog

import "testing"

// TestKeyCollapsesYouTubeTitleNoise checks the core premise of the whole
// service: the same recording uploaded under different YouTube titles must
// reduce to the same key.
func TestKeyCollapsesYouTubeTitleNoise(t *testing.T) {
	want := Key("Bad Bunny", "Tití Me Preguntó")

	variants := []struct {
		artist string
		title  string
	}{
		{"Bad Bunny", "Tití Me Preguntó (Official Video)"},
		{"Bad Bunny - Topic", "Titi Me Pregunto"},
		{"BadBunnyPR", "Bad Bunny - Tití Me Preguntó [HD] Lyrics"},
		{"Bad Bunny", "TITÍ ME PREGUNTÓ (Video Oficial) 4K"},
		{"Bad Bunny", "Tití Me Preguntó (Remastered 2023)"},
	}

	for _, v := range variants {
		if got := Key(v.artist, v.title); got != want {
			t.Errorf("Key(%q, %q) = %q, want %q", v.artist, v.title, got, want)
		}
	}
}

// TestFindDuplicateDetectsRenamedUpload verifies a differently titled upload of
// a track already in the library is reported as a duplicate.
func TestFindDuplicateDetectsRenamedUpload(t *testing.T) {
	c, err := Load(t.TempDir() + "/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(Track{Title: "Tití Me Preguntó", Artist: "Bad Bunny", Duration: 243})

	match, dup := c.FindDuplicate("BadBunnyPR", "Bad Bunny - Titi Me Pregunto (Official Video) HD", 245)
	if !dup {
		t.Fatal("expected a renamed upload of the same song to be flagged")
	}
	if match.Track.Title != "Tití Me Preguntó" {
		t.Errorf("matched the wrong track: %q", match.Track.Title)
	}
}

// TestFindDuplicateAllowsDifferentSong guards the other direction: a genuinely
// different track must not be swallowed by the fuzzy match.
func TestFindDuplicateAllowsDifferentSong(t *testing.T) {
	c, err := Load(t.TempDir() + "/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(Track{Title: "Tití Me Preguntó", Artist: "Bad Bunny", Duration: 243})

	if _, dup := c.FindDuplicate("Bad Bunny", "Moscow Mule", 245); dup {
		t.Error("a different song by the same artist must not be treated as a duplicate")
	}
}

// TestFindDuplicateRespectsDuration protects covers and live versions: same
// title, very different runtime, so it is not the same recording.
func TestFindDuplicateRespectsDuration(t *testing.T) {
	c, err := Load(t.TempDir() + "/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(Track{Title: "Tití Me Preguntó", Artist: "Bad Bunny", Duration: 243})

	if _, dup := c.FindDuplicate("Bad Bunny", "Tití Me Preguntó (En Vivo)", 402); dup {
		t.Error("a version 2.5 minutes longer must not be treated as the same recording")
	}
}

// TestFindByVideoIsExact confirms the cheap path works, which is what keeps the
// common case free of any network or yt-dlp cost.
func TestFindByVideoIsExact(t *testing.T) {
	c, err := Load(t.TempDir() + "/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(Track{VideoID: "Cr8K88UcO0s", Title: "Tití Me Preguntó", Artist: "Bad Bunny", Duration: 243})

	if _, found := c.FindByVideo("Cr8K88UcO0s"); !found {
		t.Error("a previously downloaded video id must be found")
	}
	if _, found := c.FindByVideo("aaaaaaaaaaa"); found {
		t.Error("an unknown video id must not match")
	}
}

// TestMatchesRecognisesFiledDownload covers the worker path that moves a
// finished download into the playlist.
func TestMatchesRecognisesFiledDownload(t *testing.T) {
	c, err := Load(t.TempDir() + "/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	job := c.AddPending(Pending{VideoID: "Cr8K88UcO0s", Title: "Tití Me Preguntó", Artist: "Bad Bunny", Duration: 243})

	// Navidrome reports the track from the file's tags, which may differ.
	if !job.Matches("Bad Bunny", "Titi Me Pregunto", 243) {
		t.Fatal("the same song with different accents was not recognised")
	}

	c.ResolvePending(job, "song-42")
	if c.PendingCount() != 0 {
		t.Error("resolving must clear the pending entry")
	}
	if _, found := c.FindByVideo("Cr8K88UcO0s"); !found {
		t.Error("a resolved download must enter the index so it is never downloaded twice")
	}
}

// Two songs of one artist share most of their words. With a three-word artist
// and one-word titles the overlap is 0.6, which used to be enough to file one as
// the other, or to skip it as already on its way.
func TestSongsOfOneArtistAreNotConfused(t *testing.T) {
	c, err := Load(t.TempDir() + "/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	job := c.AddPending(Pending{VideoID: "v1", Title: "Uno", Artist: "Los Tres Amigos", Duration: 200})

	if job.Matches("Los Tres Amigos", "Dos", 201) {
		t.Error("Matches() took another song of the same artist")
	}
	if p, dup := c.FindPendingDuplicate("Los Tres Amigos", "Dos", 201); dup {
		t.Errorf("FindPendingDuplicate() = %+v, want no match", p)
	}
	if p, dup := c.FindPendingDuplicate("Los Tres Amigos - Topic", "Uno (Audio Oficial)", 201); !dup || p.VideoID != "v1" {
		t.Errorf("FindPendingDuplicate() = %+v, %v; want the same song recognised", p, dup)
	}
}

// TestPersistenceSurvivesReload is what protects the index from being lost when
// the container is recreated.
func TestPersistenceSurvivesReload(t *testing.T) {
	path := t.TempDir() + "/catalog.json"

	first, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	first.Add(Track{VideoID: "Cr8K88UcO0s", Title: "Tití Me Preguntó", Artist: "Bad Bunny", Duration: 243})
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}

	second, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if second.Size() != 1 {
		t.Fatalf("reloaded catalog has %d tracks, want 1", second.Size())
	}
	if _, found := second.FindByVideo("Cr8K88UcO0s"); !found {
		t.Error("video id lookup must survive a reload")
	}
}

// Tidying the tags changes the artist a song is listed under. The video it came
// from still identifies it, so the same link must not be downloaded again.
func TestLearnVideosRecognisesARenamedSong(t *testing.T) {
	c, path := newTestCatalog(t)
	c.Replace([]Track{
		{SongID: "s1", Title: "Pero Ya No", Artist: "Bad Bunny", Duration: 160},
		{SongID: "s2", VideoID: "kept", Title: "Other", Artist: "Someone", Duration: 200},
		{SongID: "s3", Title: "Copy", Artist: "Someone", Duration: 210},
	})
	const artist = "Bad Bunny, Benito A. Martinez Ocasio"
	if _, ok := c.FindDuplicate(artist, "Pero Ya No", 160); ok {
		t.Fatal("the name alone already matches, so this test proves nothing")
	}

	n := c.LearnVideos(map[string]string{"s1": "video1", "s2": "changed", "s3": "video1", "gone": "v"})
	if n != 1 {
		t.Errorf("learned %d, want 1: s2 has a video and s3 claims a taken one", n)
	}
	if got, ok := c.FindByVideo("video1"); !ok || got.SongID != "s1" {
		t.Errorf("video1 = %+v, %v; want the first song that has it", got, ok)
	}
	if got, ok := c.FindByVideo("kept"); !ok || got.SongID != "s2" {
		t.Errorf("kept = %+v, %v; a known video must not be replaced", got, ok)
	}
	if n := c.LearnVideos(map[string]string{"s1": "video1"}); n != 0 {
		t.Errorf("learned %d the second time, want 0", n)
	}

	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := again.FindByVideo("video1"); !ok || got.SongID != "s1" {
		t.Errorf("after a restart video1 = %+v, %v", got, ok)
	}
}
