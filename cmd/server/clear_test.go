package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MrT-coder/songkey/internal/catalog"
)

func clearList(w *world, what string) (int, map[string]any) {
	w.t.Helper()
	rec := httptest.NewRecorder()
	w.handleMeTubeClear(rec, httptest.NewRequest(http.MethodPost, "/metube/clear?format=json&what="+what, nil))
	return rec.Code, decode(w.t, rec)
}

// listed shows what MeTube still has in its completed list.
func (w *world) listed() string {
	var out []string
	for _, e := range w.done {
		u := fmt.Sprint(e["url"])
		out = append(out, u[len(u)-1:])
	}
	return strings.Join(out, " ")
}

func TestClearKeepsWhatSongkeyStillNeeds(t *testing.T) {
	for what, want := range map[string]struct {
		left          string
		cleared, kept int
	}{
		"finished": {"2 3 4", 1, 1},
		"failed":   {"1 2 4", 1, 1},
		"all":      {"2 4", 2, 2},
	} {
		t.Run(what, func(t *testing.T) {
			w := newWorld(t)
			w.finish("vid00000001", "One.mp3") // filed long ago
			w.finish("vid00000002", "Two.mp3") // finished, not noticed yet
			w.breaks("vid00000003", "gone")    // its failure is on record
			w.breaks("vid00000004", "boom")    // waiting for a retry
			w.cat.AddPending(queued("vid00000002", "Two"))
			w.cat.AddPending(queued("vid00000004", "Four"))
			w.cat.Update(w.job("vid00000004"), func(p *catalog.Pending) { p.State = catalog.StateRetrying })

			status, body := clearList(w, what)
			if status != http.StatusOK || body["cleared"] != float64(want.cleared) || body["kept"] != float64(want.kept) {
				t.Fatalf("%d %v, want cleared %d, kept %d", status, body, want.cleared, want.kept)
			}
			if got := w.listed(); got != want.left {
				t.Errorf("left in MeTube: %q, want %q", got, want.left)
			}
		})
	}
}

func TestFailureSeenOnlyInMeTubeIsNotLostByClearing(t *testing.T) {
	w := newWorld(t)
	w.cfg.watchEvery = time.Minute
	w.breaks("vid00000001", "boom") // asked for in MeTube itself
	if _, body := clearList(w, "failed"); body["kept"] != float64(1) || body["cleared"] != float64(0) {
		t.Fatalf("%v, want it kept", body)
	}
	if j := w.job("vid00000001"); j.Source != catalog.SourceMeTube {
		t.Fatalf("job = %+v", j)
	}
}

func TestClearReportsWhatItCannotDo(t *testing.T) {
	w := newWorld(t)
	w.finish("vid00000001", "One.mp3")
	if status, body := clearList(w, "queue"); status != http.StatusBadRequest || errorCode(t, body) != "invalid_what" {
		t.Errorf("%d %v", status, body)
	}
	if rec := do(w.server, w.handleMeTubeClear, "/metube/clear?what=all"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d, a link must not clear anything", rec.Code)
	}
	w.stuck = true
	if status, body := clearList(w, "all"); status != http.StatusBadGateway || errorCode(t, body) != "metube_unreachable" {
		t.Errorf("MeTube ignored it: %d %v", status, body)
	}
	if w.listed() != "1" {
		t.Errorf("left %q", w.listed())
	}
	w.cfg.apiToken = "secret"
	rec := httptest.NewRecorder()
	w.handleMeTubeClear(rec, httptest.NewRequest(http.MethodPost, "/metube/clear?what=all", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d", rec.Code)
	}
}

func TestStatusNamesTheFeatures(t *testing.T) {
	w := newWorld(t)
	body := decode(t, do(w.server, w.handleStatus, "/status?format=json"))
	if got := fmt.Sprint(body["features"]); got != "[target metube_clear]" || body["version"] != version {
		t.Errorf("features %s, version %v", got, body["version"])
	}
}
