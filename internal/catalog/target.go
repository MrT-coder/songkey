package catalog

// TargetState is how far a song got on its way into an extra playlist.
type TargetState string

const (
	TargetPending TargetState = "pending"
	TargetAdded   TargetState = "added"
	// TargetPresent: the song was in that playlist before it was asked for.
	TargetPresent TargetState = "already_there"
	TargetFailed  TargetState = "failed"
)

// Target is a playlist a song was asked to go into besides the main one.
type Target struct {
	ID     string      `json:"id"`
	Name   string      `json:"name"`
	State  TargetState `json:"state"`
	Reason string      `json:"reason,omitempty"`
	// Tries counts the attempts Navidrome refused so far.
	Tries int `json:"tries,omitempty"`
}

// Copies of a job share its Targets slice, so nothing here changes one in place:
// every change builds a new slice.

// mergeTargets returns have plus the targets of want it lacks. A target that
// failed before is tried again when it is wanted again.
func mergeTargets(have, want []Target) []Target {
	if len(want) == 0 {
		return have
	}
	out := append([]Target(nil), have...)
next:
	for _, t := range want {
		for i := range out {
			if out[i].ID == t.ID {
				if out[i].State == TargetFailed {
					out[i] = t
				}
				continue next
			}
		}
		out = append(out, t)
	}
	return out
}

// AddTargets asks for more playlists for a job in progress and returns it as it
// is after that. It reports false when the job is no longer active.
func (c *Catalog) AddTargets(job Pending, targets []Target) (Pending, bool) {
	var after Pending
	ok := c.Update(job, func(p *Pending) {
		p.Targets = mergeTargets(p.Targets, targets)
		after = *p
	})
	return after, ok
}

// SettleTargets records the outcome of targets a job already has.
func (c *Catalog) SettleTargets(job Pending, settled []Target) bool {
	return c.Update(job, func(p *Pending) {
		out := append([]Target(nil), p.Targets...)
		for i := range out {
			for _, t := range settled {
				if t.ID == out[i].ID {
					out[i] = t
				}
			}
		}
		p.Targets = out
	})
}

// PendingTargets lists the extra playlists the song has not reached yet.
func (p Pending) PendingTargets() []Target {
	var out []Target
	for _, t := range p.Targets {
		if t.State == TargetPending {
			out = append(out, t)
		}
	}
	return out
}

// FreshTargets is the job's targets as a new request for it wants them: the ones
// that failed get another chance.
func (p Pending) FreshTargets() []Target {
	out := append([]Target(nil), p.Targets...)
	for i, t := range out {
		if t.State == TargetFailed {
			out[i] = Target{ID: t.ID, Name: t.Name, State: TargetPending}
		}
	}
	return out
}
