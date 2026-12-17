package catalog

import "testing"

func TestNewerRequestKeepsTheTargetsOfTheOneItReplaces(t *testing.T) {
	c, _ := newTestCatalog(t)
	gym := Target{ID: "gym", Name: "Gym", State: TargetPending}
	road := Target{ID: "road", Name: "Road", State: TargetPending}
	c.AddPending(Pending{VideoID: "x", Title: "Song", Targets: []Target{gym}})
	c.AddPending(Pending{VideoID: "x", Title: "Song", Force: true, Targets: []Target{road}})

	job, _ := c.Active("x")
	if len(job.Targets) != 2 || job.Targets[0] != road || job.Targets[1] != gym {
		t.Fatalf("targets = %+v, want both playlists", job.Targets)
	}
}

func TestAddingATargetTwice(t *testing.T) {
	c, _ := newTestCatalog(t)
	gym := Target{ID: "gym", Name: "Gym", State: TargetPending}
	job := c.AddPending(Pending{VideoID: "x", Title: "Song", Targets: []Target{gym}})
	if after, ok := c.AddTargets(job, []Target{gym}); !ok || len(after.Targets) != 1 {
		t.Fatalf("targets = %+v, want the same one", after.Targets)
	}
	c.SettleTargets(job, []Target{{ID: "gym", Name: "Gym", State: TargetFailed, Reason: "no"}})
	if job.Targets[0] != gym {
		t.Error("a copy of the job changed along with it")
	}
	if after, _ := c.AddTargets(job, []Target{gym}); after.Targets[0] != gym {
		t.Errorf("target = %+v, want the failed one tried again", after.Targets[0])
	}
}
