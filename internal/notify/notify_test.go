package notify

import (
	"strings"
	"testing"
	"time"

	"github.com/christianmeichtry/photinus/internal/quorum"
)

func TestElect(t *testing.T) {
	swarm := []string{"l1", "l2", "l3", "l4", "l5"}

	t.Run("deterministic and order independent", func(t *testing.T) {
		a := Elect("tcp db:5432", swarm)
		b := Elect("tcp db:5432", []string{"l5", "l3", "l1", "l4", "l2"})
		if a == "" || a != b {
			t.Errorf("winner depends on list order: %q vs %q", a, b)
		}
	})

	t.Run("different alerts spread across lanterns", func(t *testing.T) {
		winners := make(map[string]bool)
		alerts := []string{"tcp a:1", "tcp b:2", "disk:/ l1", "memory l2", "swap l3", "cpu l4", "skew l5", "tcp c:3"}
		for _, a := range alerts {
			winners[Elect(a, swarm)] = true
		}
		if len(winners) < 2 {
			t.Errorf("all %d alerts elected the same lantern, hashing is not spreading", len(alerts))
		}
	})

	t.Run("dead winner falls to the next, others keep their alerts", func(t *testing.T) {
		alert := "tcp db:5432"
		first := Elect(alert, swarm)
		var without []string
		for _, id := range swarm {
			if id != first {
				without = append(without, id)
			}
		}
		second := Elect(alert, without)
		if second == first || second == "" {
			t.Errorf("winner after death = %q, want a different live lantern", second)
		}
		// An alert the dead lantern did not own keeps its winner.
		for _, a := range []string{"tcp a:1", "tcp b:2", "cpu l4", "memory l2"} {
			if w := Elect(a, swarm); w != first {
				if again := Elect(a, without); again != w {
					t.Errorf("alert %q changed winner from %q to %q though its winner never died", a, w, again)
				}
			}
		}
	})

	t.Run("empty alive list elects nobody", func(t *testing.T) {
		if w := Elect("tcp db:5432", nil); w != "" {
			t.Errorf("elected %q from an empty swarm", w)
		}
	})
}

func TestTracker(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	warmup := 10 * time.Second
	afterWarmup := now.Add(warmup)

	dec := func(state string, voters int) quorum.Decision {
		votes := voters
		if state == quorum.StateUp {
			votes = 0
		}
		return quorum.Decision{Target: "db:5432", Check: "tcp", State: state, Detail: "cannot connect: connection refused",
			Votes: votes, Voters: voters, Needed: 2, SwarmSize: 3}
	}

	// newTracker returns a tracker for `self` that already saw one quiet
	// evaluation at t=0, so warmup ends at afterWarmup.
	newTracker := func(self string) (*Tracker, *[]Event) {
		var delivered []Event
		tr := New(self, warmup, 0, func(e Event) { delivered = append(delivered, e) }, nil)
		tr.Observe(nil, nil, now)
		return tr, &delivered
	}

	alive := []string{"l1", "l2", "l3"}
	winner := Elect("tcp db:5432", alive)
	var loser string
	for _, id := range alive {
		if id != winner {
			loser = id
			break
		}
	}

	t.Run("the elected lantern sends, exactly once, and recovery clears", func(t *testing.T) {
		tr, delivered := newTracker(winner)
		sent := tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, afterWarmup)
		if len(sent) != 1 || sent[0].Kind != "down" {
			t.Fatalf("sent = %+v, want one down event", sent)
		}
		// Still down: silence.
		for i := 1; i <= 3; i++ {
			if again := tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, afterWarmup.Add(time.Duration(i)*time.Second)); len(again) != 0 {
				t.Fatalf("flash %d re-sent an ongoing outage: %+v", i, again)
			}
		}
		// Recovery after down fires once, as recovered.
		rec := tr.Observe([]quorum.Decision{dec(quorum.StateUp, 3)}, alive, afterWarmup.Add(10*time.Second))
		if len(rec) != 1 || rec[0].Kind != "recovered" {
			t.Fatalf("recovery sent %+v, want one recovered event", rec)
		}
		if len(*delivered) != 2 {
			t.Errorf("sender saw %d events, want 2", len(*delivered))
		}
	})

	t.Run("a warning is announced as a warning, and clears as cleared", func(t *testing.T) {
		tr, delivered := newTracker(winner)
		sent := tr.Observe([]quorum.Decision{dec(quorum.StateWarn, 3)}, alive, afterWarmup)
		if len(sent) != 1 || sent[0].Kind != "warning" {
			t.Fatalf("sent = %+v, want one warning event", sent)
		}
		if !strings.Contains(sent[0].Detail, "warns") || !strings.Contains(sent[0].Detail, "connection refused") {
			t.Errorf("warning sentence = %q, want the complaint in it", sent[0].Detail)
		}
		// Escalation to down pages again, as down. The transitions sit
		// outside the flap window on purpose: rapid bouncing is damping's
		// business and tested there.
		esc := tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, afterWarmup.Add(11*time.Minute))
		if len(esc) != 1 || esc[0].Kind != "down" {
			t.Fatalf("escalation sent %+v, want one down event", esc)
		}
		// Back to merely warning.
		deesc := tr.Observe([]quorum.Decision{dec(quorum.StateWarn, 3)}, alive, afterWarmup.Add(22*time.Minute))
		if len(deesc) != 1 || deesc[0].Kind != "warning" {
			t.Fatalf("de-escalation sent %+v, want one warning event", deesc)
		}
		// All the way up: cleared, not recovered, since it was only warning.
		clr := tr.Observe([]quorum.Decision{dec(quorum.StateUp, 3)}, alive, afterWarmup.Add(33*time.Minute))
		if len(clr) != 1 || clr[0].Kind != "cleared" {
			t.Fatalf("clear sent %+v, want one cleared event", clr)
		}
		if len(*delivered) != 4 {
			t.Errorf("sender saw %d events, want 4", len(*delivered))
		}
	})

	t.Run("a lantern that lost the election stays silent", func(t *testing.T) {
		tr, delivered := newTracker(loser)
		tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, afterWarmup)
		tr.Observe([]quorum.Decision{dec(quorum.StateUp, 3)}, alive, afterWarmup.Add(time.Second))
		if len(*delivered) != 0 {
			t.Errorf("losing lantern sent %+v", *delivered)
		}
	})

	t.Run("no events during warmup", func(t *testing.T) {
		tr, delivered := newTracker(winner)
		if sent := tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, now.Add(warmup/2)); len(sent) != 0 {
			t.Errorf("warmup sent %+v", sent)
		}
		if len(*delivered) != 0 {
			t.Errorf("sender saw %d events during warmup", len(*delivered))
		}
	})

	t.Run("unknown is not recovered", func(t *testing.T) {
		tr, delivered := newTracker(winner)
		tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, afterWarmup)
		// Every observation went stale: voters 0 says unknown, not up.
		if sent := tr.Observe([]quorum.Decision{dec(quorum.StateUp, 0)}, alive, afterWarmup.Add(time.Second)); len(sent) != 0 {
			t.Fatalf("stale subject produced %+v, want silence", sent)
		}
		// Fresh observations agree it is still down: no second page either.
		if sent := tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, afterWarmup.Add(2*time.Second)); len(sent) != 0 {
			t.Fatalf("state survived the gap but re-paged: %+v", sent)
		}
		if len(*delivered) != 1 {
			t.Errorf("sender saw %d events, want exactly the first page", len(*delivered))
		}
	})

	t.Run("the next winner takes over when the elected lantern dies", func(t *testing.T) {
		// Run trackers for every other lantern; kill the winner mid-outage.
		var survivors []string
		for _, id := range alive {
			if id != winner {
				survivors = append(survivors, id)
			}
		}
		next := Elect("tcp db:5432", survivors)

		took := 0
		for _, self := range survivors {
			tr, delivered := newTracker(self)
			tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, afterWarmup)
			tr.Observe([]quorum.Decision{dec(quorum.StateDown, 2)}, survivors, afterWarmup.Add(5*time.Second))
			if len(*delivered) > 0 {
				took += len(*delivered)
				if self != next {
					t.Errorf("lantern %s took over though %s is the next winner", self, next)
				}
			}
		}
		if took != 1 {
			t.Errorf("takeover produced %d pages, want exactly 1", took)
		}
	})

	t.Run("membership growth does not re-page an ongoing outage", func(t *testing.T) {
		tr, delivered := newTracker(winner)
		tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, alive, afterWarmup)
		grown := append([]string{"l0", "l4", "l5"}, alive...)
		if sent := tr.Observe([]quorum.Decision{dec(quorum.StateDown, 3)}, grown, afterWarmup.Add(time.Second)); len(sent) != 0 {
			t.Errorf("new lanterns joining re-paged: %+v", sent)
		}
		if len(*delivered) != 1 {
			t.Errorf("sender saw %d events, want 1", len(*delivered))
		}
	})

	t.Run("authority warnings carry the host's own words", func(t *testing.T) {
		d := quorum.Decision{Target: "l1", Check: "swap", State: quorum.StateWarn,
			Detail: "swap is 84% used, 4.2 GiB of 5.0 GiB, threshold is 80%",
			Votes:  1, Voters: 1, Needed: 1, SwarmSize: 3, Authority: true}
		self := Elect("swap l1", alive)
		tr, delivered := newTracker(self)
		tr.Observe([]quorum.Decision{d}, alive, afterWarmup)
		if len(*delivered) != 1 {
			t.Fatalf("sender saw %d events, want 1", len(*delivered))
		}
		got := (*delivered)[0]
		if got.Kind != "warning" {
			t.Errorf("kind = %q, want warning", got.Kind)
		}
		if !strings.Contains(got.Detail, "swap on l1 warns") || !strings.Contains(got.Detail, "84% used") {
			t.Errorf("sentence = %q, want the host's own words in it", got.Detail)
		}
	})
}

func TestFlapDamping(t *testing.T) {
	base := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	alive := []string{"l1", "l2", "l3"}
	winner := Elect("tcp db:5432", alive)

	dec := func(state string) quorum.Decision {
		votes := 3
		if state == quorum.StateUp {
			votes = 0
		}
		return quorum.Decision{Target: "db:5432", Check: "tcp", State: state, Votes: votes, Voters: 3, Needed: 2, SwarmSize: 3}
	}
	newTracker := func() (*Tracker, *[]Event) {
		var delivered []Event
		tr := New(winner, 0, 0, func(e Event) { delivered = append(delivered, e) }, nil)
		tr.Observe(nil, nil, base.Add(-time.Hour))
		return tr, &delivered
	}

	t.Run("a storm collapses into one flapping page and one settled page", func(t *testing.T) {
		tr, delivered := newTracker()
		// Bounce every 30 seconds, Bespin style.
		state, last := quorum.StateDown, quorum.StateDown
		when := base
		for i := 0; i < 12; i++ {
			tr.Observe([]quorum.Decision{dec(state)}, alive, when)
			last = state
			if state == quorum.StateDown {
				state = quorum.StateUp
			} else {
				state = quorum.StateDown
			}
			when = when.Add(30 * time.Second)
		}
		kinds := []string{}
		for _, e := range *delivered {
			kinds = append(kinds, e.Kind)
		}
		// First bounces page normally (down, recovered, down), the fourth
		// transition inside the window trips the damper.
		flaps := 0
		for _, k := range kinds {
			if k == "flapping" {
				flaps++
			}
		}
		if flaps != 1 {
			t.Fatalf("kinds = %v, want exactly one flapping page", kinds)
		}
		if len(kinds) > 4 {
			t.Fatalf("kinds = %v: the storm was not damped", kinds)
		}
		// Now hold the last state long enough to settle.
		settled := when.Add(settleAfter + time.Minute)
		tr.Observe([]quorum.Decision{dec(last)}, alive, settled)
		kinds = nil
		for _, e := range *delivered {
			kinds = append(kinds, e.Kind)
		}
		if kinds[len(kinds)-1] != "settled" {
			t.Fatalf("kinds = %v, want a settled page at the end", kinds)
		}
	})

	t.Run("a fresh outage after settling pages normally again", func(t *testing.T) {
		tr, delivered := newTracker()
		when := base
		state := quorum.StateDown
		for i := 0; i < 6; i++ {
			tr.Observe([]quorum.Decision{dec(state)}, alive, when)
			if state == quorum.StateDown {
				state = quorum.StateUp
			} else {
				state = quorum.StateDown
			}
			when = when.Add(30 * time.Second)
		}
		// settle at up
		tr.Observe([]quorum.Decision{dec(quorum.StateUp)}, alive, when.Add(settleAfter+time.Minute))
		before := len(*delivered)
		// a real outage hours later must page immediately
		late := when.Add(2 * time.Hour)
		tr.Observe([]quorum.Decision{dec(quorum.StateDown)}, alive, late)
		if len(*delivered) != before+1 || (*delivered)[len(*delivered)-1].Kind != "down" {
			t.Fatalf("real outage after settling did not page: %+v", (*delivered)[before:])
		}
	})
}

func TestTrackerForgetsVanishedSubjects(t *testing.T) {
	tr := New("l1", 0, 0, func(Event) {}, nil)
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	d := quorum.Decision{Target: "db:5432", Check: "tcp", State: quorum.StateDown,
		Votes: 2, Voters: 2, Needed: 2}
	tr.Observe([]quorum.Decision{d}, []string{"l1"}, now)
	if _, ok := tr.state["tcp db:5432"]; !ok {
		t.Fatal("subject not tracked after a decision")
	}
	// Mentioned again a day later: retained.
	tr.Observe([]quorum.Decision{d}, []string{"l1"}, now.Add(24*time.Hour))
	// Absent for four days: evicted.
	tr.Observe(nil, []string{"l1"}, now.Add(24*time.Hour+73*time.Hour))
	if _, ok := tr.state["tcp db:5432"]; ok {
		t.Error("a subject unmentioned for three days is still tracked")
	}
}

func TestDownHoldDown(t *testing.T) {
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	const hold = 30 * time.Second
	down := quorum.Decision{Target: "bespin", Check: "lantern", State: quorum.StateDown, Votes: 3, Voters: 4, Needed: 3}
	up := quorum.Decision{Target: "bespin", Check: "lantern", State: quorum.StateUp, Votes: 0, Voters: 4, Needed: 3}

	t.Run("a blip shorter than the delay never pages", func(t *testing.T) {
		var sent []Event
		tr := New("l1", 0, hold, func(e Event) { sent = append(sent, e) }, nil)
		tr.Observe([]quorum.Decision{down}, []string{"l1"}, now)                     // t=0, held
		tr.Observe([]quorum.Decision{down}, []string{"l1"}, now.Add(10*time.Second)) // still held
		tr.Observe([]quorum.Decision{up}, []string{"l1"}, now.Add(12*time.Second))   // recovered
		if len(sent) != 0 {
			t.Fatalf("a 12s outage paged: %+v", sent)
		}
	})

	t.Run("an outage past the delay pages once, then recovers", func(t *testing.T) {
		var sent []Event
		tr := New("l1", 0, hold, func(e Event) { sent = append(sent, e) }, nil)
		tr.Observe([]quorum.Decision{down}, []string{"l1"}, now)                     // held
		tr.Observe([]quorum.Decision{down}, []string{"l1"}, now.Add(20*time.Second)) // still held
		tr.Observe([]quorum.Decision{down}, []string{"l1"}, now.Add(35*time.Second)) // past delay: page
		tr.Observe([]quorum.Decision{up}, []string{"l1"}, now.Add(50*time.Second))   // recovered: page
		if len(sent) != 2 || sent[0].Kind != "down" || sent[1].Kind != "recovered" {
			t.Fatalf("want down then recovered, got %+v", sent)
		}
	})

	t.Run("the delay guards every check, not just the lantern", func(t *testing.T) {
		var sent []Event
		tr := New("l1", 0, hold, func(e Event) { sent = append(sent, e) }, nil)
		tcp := quorum.Decision{Target: "db:5432", Check: "tcp", State: quorum.StateDown, Votes: 3, Voters: 3, Needed: 2}
		tcpUp := quorum.Decision{Target: "db:5432", Check: "tcp", State: quorum.StateUp, Votes: 0, Voters: 3, Needed: 2}
		tr.Observe([]quorum.Decision{tcp}, []string{"l1"}, now)
		tr.Observe([]quorum.Decision{tcpUp}, []string{"l1"}, now.Add(15*time.Second))
		if len(sent) != 0 {
			t.Fatalf("a 15s tcp blip paged under the delay: %+v", sent)
		}
	})

	t.Run("a delay of zero pages immediately", func(t *testing.T) {
		var sent []Event
		tr := New("l1", 0, 0, func(e Event) { sent = append(sent, e) }, nil)
		tr.Observe([]quorum.Decision{down}, []string{"l1"}, now)
		if len(sent) != 1 || sent[0].Kind != "down" {
			t.Fatalf("zero delay should page at once, got %+v", sent)
		}
	})

	t.Run("a warning is not held", func(t *testing.T) {
		var sent []Event
		tr := New("l1", 0, hold, func(e Event) { sent = append(sent, e) }, nil)
		warn := quorum.Decision{Target: "jawa", Check: "swap", State: quorum.StateWarn, Votes: 1, Voters: 1, Needed: 1, Authority: true}
		tr.Observe([]quorum.Decision{warn}, []string{"l1"}, now)
		if len(sent) != 1 || sent[0].Kind != "warning" {
			t.Fatalf("warning should page immediately, got %+v", sent)
		}
	})
}

func TestCriticalStamping(t *testing.T) {
	set := map[string]bool{"http https://client.example": true}
	var got []Event
	s := Critical(set, func(e Event) { got = append(got, e) })

	tests := []struct {
		name string
		ev   Event
		want bool
	}{
		{"a marked watch is critical", Event{Kind: "down", Check: "http", Target: "https://client.example"}, true},
		{"an unmarked watch is routine", Event{Kind: "down", Check: "http", Target: "https://blog.example"}, false},
		{"lantern liveness is always critical", Event{Kind: "down", Check: "lantern", Target: "ewok"}, true},
		// The members of a blackout are routine by definition: the operator
		// marked each site routine, never the machine losing all of them.
		{"a blackout is always critical", Event{Kind: "down", Check: "blackout", Target: "178.105.34.71"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got = nil
			s(tt.ev)
			if len(got) != 1 {
				t.Fatalf("stamping must forward every event, got %d", len(got))
			}
			if got[0].Critical != tt.want {
				t.Errorf("Critical = %v, want %v", got[0].Critical, tt.want)
			}
		})
	}
}

func TestPushOnly(t *testing.T) {
	tests := []struct {
		name string
		ev   Event
		sent bool
	}{
		{"critical down pushes", Event{Kind: "down", Critical: true}, true},
		{"critical recovered pushes", Event{Kind: "recovered", Critical: true}, true},
		{"critical flapping pushes", Event{Kind: "flapping", Critical: true}, true},
		{"critical settled pushes", Event{Kind: "settled", Critical: true}, true},
		{"a warning never pushes, even critical", Event{Kind: "warning", Critical: true}, false},
		{"cleared never pushes", Event{Kind: "cleared", Critical: true}, false},
		{"a routine down stays off the phone", Event{Kind: "down", Critical: false}, false},
		{"a routine recovered stays off the phone", Event{Kind: "recovered", Critical: false}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []Event
			PushOnly(func(e Event) { got = append(got, e) })(tt.ev)
			if sent := len(got) == 1; sent != tt.sent {
				t.Errorf("sent = %v, want %v", sent, tt.sent)
			}
		})
	}
}

// TestBlackoutPagesThoughItsMembersAreRoutine is the 2026-08-31 morning in
// one test: a host takes every watched site with it, not one of them is
// marked critical, and the operator must still be woken about the machine.
func TestBlackoutPagesThoughItsMembersAreRoutine(t *testing.T) {
	var pushed []Event
	// No watch is marked critical here, exactly as the fleet had it.
	send := Critical(map[string]bool{}, PushOnly(func(e Event) { pushed = append(pushed, e) }))
	tr := New("bespin", 0, 0, send, nil)
	alive := []string{"bespin"}
	now := time.Now()
	routine := quorum.Decision{Check: "http", Target: "https://agence360.ch", State: quorum.StateDown,
		Votes: 1, Voters: 1, Needed: 1}
	dark := quorum.Decision{Check: "blackout", Target: "178.105.34.71", State: quorum.StateDown,
		Detail: "every watched service at this address is down, 6 across 3 sites", Votes: 6, Voters: 6, Needed: 3}

	tr.Observe([]quorum.Decision{routine, dark}, alive, now)

	if len(pushed) != 1 {
		t.Fatalf("pushed %d events, want exactly the blackout: %+v", len(pushed), pushed)
	}
	if pushed[0].Check != "blackout" {
		t.Errorf("pushed %q, want the blackout; the routine site must stay on the panel", pushed[0].Check)
	}
	if !strings.Contains(pushed[0].Detail, "blackout at 178.105.34.71") {
		t.Errorf("detail %q does not name the dark machine", pushed[0].Detail)
	}
}

// A lantern that is dead for good: six survivors vote it down, but their
// votes arrive late and some age out. No lantern ever says it is up.
func TestDeadLanternNeverRecoversOnExpiredVotes(t *testing.T) {
	t0 := time.Date(2026, 7, 20, 15, 0, 0, 0, time.UTC)
	const maxAge = 10 * time.Second
	voters := []string{"l1", "l2", "l3", "l4", "l5", "l6"}
	obsAt := func(fresh int, now time.Time) []quorum.Observation {
		var obs []quorum.Observation
		for i, v := range voters {
			seen := now.Add(-time.Second)
			if i >= fresh {
				seen = now.Add(-15 * time.Second) // past maxAge
			}
			obs = append(obs, quorum.Observation{Observer: v, Target: "gone", Check: "lantern",
				State: quorum.StateDown, Detail: "stopped answering gossip", Seen: seen})
		}
		return obs
	}
	dips := map[int]bool{100: true, 103: true, 220: true, 380: true, 381: true, 520: true}
	var sent []Event
	tr := New(Elect("lantern gone", voters), 0, 2*time.Minute, func(e Event) { sent = append(sent, e) }, nil)
	now := t0
	for step := 0; step < 600; step++ { // 20 minutes of 2s flashes
		fresh := 6
		if dips[step] {
			fresh = 3 // a few flashes late: only 3 fresh down votes, quorum is 4
		}
		d := quorum.Decide("gone", "lantern", obsAt(fresh, now), 7, maxAge, now)
		tr.Observe([]quorum.Decision{d}, voters, now)
		now = now.Add(2 * time.Second)
	}
	for _, e := range sent {
		t.Logf("sent %s: %s", e.Kind, e.Detail)
	}
	if len(sent) != 1 || sent[0].Kind != "down" {
		t.Fatalf("a dead lantern should page down exactly once, got %d events", len(sent))
	}
}
