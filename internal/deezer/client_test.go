package deezer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSearchAsksOnceAndReadsAlbums(t *testing.T) {
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.URL.Path == "/album/7" {
			fmt.Fprint(w, `{"id":7,"title":"T","artist":{"name":"A"},"record_type":"ep","release_date":"2020-01-02","nb_tracks":1,"tracks":{"data":[{"id":1,"title":"S","duration":9}]}}`)
			return
		}
		if got := r.URL.Query().Get("q"); got != `artist:"Simón & C" track:"a+b"` {
			t.Errorf("query %q", got)
		}
		fmt.Fprint(w, `{"data":[{"id":1,"title":"S","album":{"id":7}}]}`)
	}))
	defer srv.Close()
	c := New(srv.URL+"/", time.Second)
	for i := 0; i < 2; i++ {
		got, err := c.Search(context.Background(), `artist:"Simón & C" track:"a+b"`)
		if err != nil || len(got) != 1 || got[0].Album.ID != 7 {
			t.Fatalf("Search() = %+v, %v", got, err)
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times for the same thing", asked)
	}
	a, err := c.Album(context.Background(), 7)
	if err != nil || a.Total != 1 || a.Type != "ep" || a.Tracks.Data[0].Duration != 9 {
		t.Errorf("Album() = %+v, %v", a, err)
	}
}

// Deezer reports its errors with status 200. They must not be remembered.
func TestErrorsAreReportedAndNotKept(t *testing.T) {
	answers := []string{`{"error":{"code":4,"message":"Quota limit exceeded"}}`, `<html>`, `{"data":[{"id":1}]}`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, answers[0])
		answers = answers[1:]
	}))
	defer srv.Close()
	c := New(srv.URL, time.Second)
	if _, err := c.Search(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "Quota") {
		t.Errorf("first error = %v", err)
	}
	if _, err := c.Search(context.Background(), "x"); err == nil {
		t.Error("a page was taken for an answer")
	}
	if got, err := c.Search(context.Background(), "x"); err != nil || len(got) != 1 {
		t.Errorf("after the errors: %+v, %v", got, err)
	}
}
