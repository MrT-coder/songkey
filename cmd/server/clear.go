package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/MrT-coder/songkey/internal/metube"
	"github.com/MrT-coder/songkey/internal/youtube"
)

// clearResult is the JSON reply of /metube/clear.
type clearResult struct {
	Cleared int `json:"cleared"`
	// Kept counts the entries left because a job still needs them.
	Kept int `json:"kept"`
}

// handleMeTubeClear tidies MeTube's completed list: what=finished, failed or all.
//
// Clearing it in MeTube itself can hide an answer songkey has not read yet, and
// the song is then taken for lost and downloaded again. Here the entry of every
// song that is still being worked on is left alone.
func (s *server) handleMeTubeClear(w http.ResponseWriter, r *http.Request) {
	p := readParams(r)
	if !s.authorize(w, r, p) {
		return
	}
	asJSON := wantsJSON(p)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		replyError(w, asJSON, http.StatusMethodNotAllowed, "method_not_allowed", "clearing needs a POST request")
		return
	}
	kinds, ok := map[string][]metube.Where{
		"finished": {metube.Finished},
		"failed":   {metube.Errored},
		"all":      {metube.Finished, metube.Errored},
	}[p["what"]]
	if !ok {
		replyError(w, asJSON, http.StatusBadRequest, "invalid_what", "what must be finished, failed or all")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res, err := s.clearMeTube(ctx, kinds)
	if err != nil {
		log.Printf("clearing MeTube: %v", err)
		replyError(w, asJSON, http.StatusBadGateway, "metube_unreachable", "MeTube could not clear its list: "+err.Error())
		return
	}
	log.Printf("MeTube list cleared (%s): %d removed, %d kept", p["what"], res.Cleared, res.Kept)
	if asJSON {
		writeJSON(w, http.StatusOK, res)
		return
	}
	msg := fmt.Sprintf("CLEARED: %d", res.Cleared)
	if res.Kept > 0 {
		msg += fmt.Sprintf("\nKept: %d, songkey is still working on them", res.Kept)
	}
	reply(w, http.StatusOK, msg)
}

func (s *server) clearMeTube(ctx context.Context, kinds []metube.Where) (clearResult, error) {
	// A download requested in MeTube itself that failed is only known from its
	// list, so it becomes a job before the list goes.
	if s.cfg.watchEvery > 0 {
		if err := s.adoptFromMeTube(ctx); err != nil {
			return clearResult{}, err
		}
	}
	history, err := s.mt.History(ctx)
	if err != nil {
		return clearResult{}, err
	}

	var res clearResult
	var urls []string
	asked := make(map[string]bool)
	for _, e := range history {
		wanted := false
		for _, kind := range kinds {
			wanted = wanted || e.Where == kind
		}
		if !wanted {
			continue
		}
		if videoID, ok := youtube.ExtractID(e.URL); ok {
			if _, active := s.cat.Active(videoID); active {
				res.Kept++
				continue
			}
		}
		urls, asked[e.URL] = append(urls, e.URL), true
	}
	if len(urls) == 0 {
		return res, nil
	}
	if err := s.mt.Clear(ctx, urls); err != nil {
		return clearResult{}, err
	}

	// MeTube says ok whatever happens, so the count comes from looking again.
	res.Cleared = len(urls)
	after, err := s.mt.History(ctx)
	if err != nil {
		log.Printf("counting what MeTube cleared: %v", err)
		return res, nil
	}
	for _, e := range after {
		if asked[e.URL] && e.Where != metube.InQueue {
			res.Cleared--
		}
	}
	if res.Cleared == 0 {
		return clearResult{}, fmt.Errorf("it accepted the request but still lists all %d entries", len(urls))
	}
	return res, nil
}
