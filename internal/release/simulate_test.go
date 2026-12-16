package release

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Jaws-Platform/contract/pipeline"
)

// container is what a host runs, or what it last ran.
type container struct {
	revision, attempt, image string
	began                    time.Time
	running                  bool
	seenToRestart            bool // it restarted after a look that had counted enough to tell
}

type change struct {
	image, mode, outcome, expected string
	left                           int // passes until it settles
	wasStopped                     bool
}

// modelHost follows the documented states of host adapter v0.5.0: it runs each
// attempt once, rolls a failed deploy back, and stops after a failed restore.
type modelHost struct {
	now     container
	changes map[string]*change
	open    string
	serial  int
}

func (h *modelHost) name() string { h.serial++; return fmt.Sprintf("rev-%d", h.serial) }

func (h *modelHost) observe(attempt string, now time.Time) *Host {
	answer := &Host{State: HostUncertain, Outcome: "unknown"}
	if c := h.changes[attempt]; c != nil {
		answer.Outcome = c.outcome
	}
	if h.open != "" {
		return answer
	}
	answer.Revision, answer.Attempt, answer.Image, answer.State = h.now.revision, h.now.attempt, h.now.image, HostStopped
	if h.now.running {
		seconds := int64(now.Sub(h.now.began) / time.Second)
		answer.State, answer.RunningSeconds = HostReady, &seconds
	}
	return answer
}

// world is one release with everything around it.
type world struct {
	t          *testing.T
	random     *rand.Rand
	now        time.Time
	release    State
	hosts      []*modelHost
	before     []container // what each stage ran before its first Apply
	approved   map[string]bool
	happened   map[string]bool // "STAGE EVENT"
	touched    bool            // someone else changed a host, or a person closed a held release
	calm       bool            // no more faults: the release must come to an end
	history    []string
	serial     int
	onTheirWay []command
	last       *Report // for a report that arrives twice
}

func (w *world) chance(percent int) bool { return !w.calm && w.random.IntN(100) < percent }

func (w *world) note(format string, args ...any) {
	w.history = append(w.history, w.now.Format("15:04:05 ")+fmt.Sprintf(format, args...))
}

func (w *world) broken(format string, args ...any) {
	w.t.Helper()
	w.t.Fatalf("%s\n%s", fmt.Sprintf(format, args...), strings.Join(w.history, "\n"))
}

func (w *world) id() string {
	w.serial++
	return fmt.Sprintf("30000000-0000-4000-8000-%012d", w.serial)
}

// keep stores the next record the way the database does.
func (w *world) keep(next State, events []Event) {
	raw, err := json.Marshal(next)
	var back State
	if err != nil || json.Unmarshal(raw, &back) != nil || !reflect.DeepEqual(back, next) {
		w.broken("a record does not survive storage: %s", raw)
	}
	for _, event := range events {
		if event.Type == "healthy" && w.hosts[w.release.At].now.seenToRestart {
			w.broken("stage %s was healthy although its container restarted", w.release.Stages[w.release.At].Name)
		}
		w.happened[fmt.Sprint(event.Detail.(map[string]any)["stage"], " ", event.Type)] = true
	}
	if w.release.Open() && !next.Open() {
		w.ended(next)
	}
	for i, stage := range next.Stages {
		if now := w.hosts[i].now; stage.Passed && !w.release.Stages[i].Passed && !w.touched && (now.image != next.Image || now.attempt != stage.Attempt) {
			w.broken("stage %s passed while its host holds %s from %s", stage.Name, now.image[7:9], now.attempt)
		}
	}
	if !w.release.Open() && len(events) > 0 {
		w.broken("a finished release changed")
	}
	w.release = back
	if len(events) > 0 {
		w.note("%s -> %s %s %s", types(events), next.Status, next.Step, next.Reason)
	}
}

// command is an Apply on its way to a host.
type command struct {
	arrives                        time.Time
	index                          int
	attempt, expected, image, mode string
}

// send hands an Apply to Systems Manager, which may take a minute to deliver it.
func (w *world) send(index int, attempt, expected, image, mode string) {
	c := command{w.now, index, attempt, expected, image, mode}
	if w.chance(30) {
		c.arrives = w.now.Add(time.Duration(w.random.IntN(60)) * time.Second)
	}
	w.onTheirWay = append(w.onTheirWay, c)
	w.deliver()
}

// deliver gives hosts what has arrived. No host may begin anything for a
// release that nobody watches.
func (w *world) deliver() {
	var left []command
	for _, c := range w.onTheirWay {
		if w.now.Before(c.arrives) {
			left = append(left, c)
			continue
		}
		h := w.hosts[c.index]
		if h.changes[c.attempt] == nil && h.open == "" && c.expected == h.now.revision && w.release.Status != Running {
			w.broken("the host begins %s while the release is %s %s", c.attempt, w.release.Status, w.release.Reason)
		}
		w.apply(c.index, c.attempt, c.expected, c.image, c.mode)
	}
	w.onTheirWay = left
}

// apply is what the host does with a command, and where the rules are checked.
func (w *world) apply(index int, attempt, expected, image, mode string) {
	h := w.hosts[index]
	w.note("apply %s to %s: %s %s", mode, w.release.Stages[index].Name, attempt, image[7:9])
	if mode == "deploy" {
		for i := range index {
			if !w.release.Stages[i].Passed {
				w.broken("stage %d was deployed before stage %d passed", index, i)
			}
		}
		if w.release.Pipeline.Stages[index].Approval != "" && !w.approved[attempt] {
			w.broken("a deploy without an approval of its attempt")
		}
		if image != w.release.Image {
			w.broken("a deploy of another image")
		}
	} else if image != w.release.Stages[index].ReplacesImage {
		w.broken("a restore to an image that the stage did not run before")
	}
	if c := h.changes[attempt]; c != nil {
		if c.image != image || c.mode != mode || c.expected != expected {
			w.broken("one attempt was sent with two meanings: over %s, then over %s", c.expected, expected)
		}
		return // It runs an attempt once, and continues an open one.
	}
	if h.open != "" {
		return
	}
	c := &change{image: image, mode: mode, expected: expected, outcome: "open", left: w.random.IntN(4)}
	h.changes[attempt] = c
	if expected != h.now.revision {
		c.outcome = "rejected"
		return
	}
	if w.before[index] == (container{}) {
		w.before[index] = h.now
	}
	c.wasStopped = !h.now.running
	h.open = attempt
}

// settle moves the open change of each host along.
func (w *world) settle() {
	for _, h := range w.hosts {
		c := h.changes[h.open]
		if c == nil {
			continue
		}
		if c.left--; c.left > 0 {
			continue
		}
		attempt := h.open
		h.open = ""
		start := func(attempt, image string) { h.now = container{h.name(), attempt, image, w.now, true, false} }
		switch {
		case w.chance(10): // preparation failed, and nothing changed
			c.outcome = "failed"
		case !w.chance(25):
			start(attempt, c.image)
			c.outcome = "ready"
		case c.mode == "restore":
			h.now, c.outcome = container{h.name(), attempt, c.image, time.Time{}, false, false}, "failed"
		case c.wasStopped:
			h.now, c.outcome = container{h.name(), attempt, h.now.image, time.Time{}, false, false}, "failed"
		case w.chance(20):
			h.now, c.outcome = container{h.name(), attempt, h.now.image, time.Time{}, false, false}, "failed"
		default:
			start("rollback-"+attempt, h.now.image)
			c.outcome = "rolled-back"
		}
		w.note("host settled %s: %s", attempt, c.outcome)
	}
}

// work is a Worker of plan 7: it looks, checks what is its own to check, and
// sends only what the host has not begun or has stopped waiting for.
func (w *world) work(i *Instruction) Report {
	index := 0
	for w.release.Stages[index].Name != i.Stage {
		index++
	}
	h := w.hosts[index]
	r := Report{ClaimVersion: i.ClaimVersion, Attempt: i.Attempt}
	if w.chance(5) {
		return r // the host did not answer
	}
	if h.open != "" && w.random.IntN(2) == 0 {
		r.Host = &Host{State: HostBusy}
		return r
	}
	r.Host = h.observe(i.Attempt, w.now)
	begun := r.Host.Outcome != "unknown"
	switch i.Action {
	case ActionPrepare:
		if w.chance(10) {
			r.Host, r.Refused = nil, ImageMissing
		}
	case ActionDeploy:
		if begun {
			if r.Host.Outcome == "open" {
				r.Sent = true
				w.send(index, i.Attempt, i.ExpectedRevision, i.Image, "deploy")
			}
			return r
		}
		if w.release.Pipeline.Stages[index].Approval != "" {
			if i.Approval == nil {
				w.broken("a deploy instruction without its approval")
			}
			a, err := pipeline.Verify(*i.Approval, signer.Public().(ed25519.PublicKey))
			if err != nil || a.Attempt != i.DeployAttempt || a.ReplacesRevision != i.ReplacesRevision || a.Pipeline != i.Pipeline {
				w.broken("the approval is for something else: %+v %v", a, err)
			}
			if w.chance(5) {
				r.Refused = ApprovalExpired
				return r
			}
		}
		if index > 0 && w.chance(5) {
			r.Refused = EarlierStageChanged
			return r
		}
		if h.now.revision != i.ReplacesRevision {
			r.Refused = TargetChanged
			return r
		}
		r.Sent = true
		w.send(index, i.Attempt, i.ExpectedRevision, i.Image, "deploy")
	case ActionCheck:
		if r.Host.State == HostReady && r.Host.Attempt == i.Attempt && !w.chance(5) {
			r.Check = &Check{Outcome: "passed", CommandID: "c", EvidenceDigest: digest("7")}
			if w.chance(20) {
				r.Check.Outcome, r.Check.Reason = "failed", "exit_nonzero"
			}
		}
	case ActionRestore:
		if begun && r.Host.Outcome != "open" {
			return r
		}
		if !begun {
			ours := h.now.attempt == i.DeployAttempt || pipeline.RestoreOf(h.now.attempt, i.DeployAttempt) || h.now.attempt == "rollback-"+i.DeployAttempt
			if !ours && (h.now.running || h.now.revision != i.ReplacesRevision) {
				r.Refused = NotOurs
				return r
			}
			if h.now.revision != i.ExpectedRevision {
				return r // Beacon learns the new revision from the answer.
			}
		}
		// An open attempt is sent again as it began. The host does not say how.
		r.Sent = true
		w.send(index, i.Attempt, i.ExpectedRevision, i.Image, "restore")
	}
	return r
}

// people decide, now and then, what Beacon leaves to them.
func (w *world) people() {
	s := w.release
	switch {
	case s.Status == Waiting && (w.calm || w.chance(60)):
		if w.chance(10) {
			next, events, _ := DecideCancel(s, owner, w.now)
			w.keep(next, events)
			return
		}
		next, events, err := DecideApprove(s, sign(w.t, approval(s, w.now)), owner, w.now)
		if err != nil {
			w.broken("an approval of exactly what waits was refused: %v", err)
		}
		w.approved[s.Stages[s.At].Attempt] = true
		w.keep(next, events)
	case s.Status == Held && (w.calm || w.chance(50)):
		if w.random.IntN(100) < 25 { // Also without new faults: a retry may never help.
			if next, events, err := DecideCancel(s, owner, w.now); err == nil {
				w.touched = true // Closing a held release leaves the host as it is.
				w.keep(next, events)
			}
			return
		}
		next, events, err := DecideRetry(s, owner, w.now)
		if err != nil {
			w.broken("a held release has no way on: %v", err)
		}
		w.keep(next, events)
	case s.Status == Running && w.chance(2):
		if next, events, err := DecideCancel(s, owner, w.now); err == nil {
			w.keep(next, events)
		}
	}
}

// accidents happen to hosts.
func (w *world) accidents() {
	for i, h := range w.hosts {
		if h.open != "" {
			continue
		}
		switch {
		case w.chance(2):
			h.now.running = false
			w.note("a container stopped")
		case w.chance(1) && h.now.running:
			h.now.began = w.now
			h.now.seenToRestart = w.release.At == i && w.release.Step == Healthy && w.release.Stages[i].HealthyLast > 10
			w.note("a container restarted")
		case w.random.IntN(400) == 0 && !w.calm:
			h.now = container{h.name(), "manual", digest("d"), w.now, true, false}
			w.touched = true
			w.note("someone else deployed")
		}
	}
}

func (w *world) ended(s State) {
	if s.Status == Completed {
		for i, stage := range s.Stages {
			if !stage.Passed {
				w.broken("completed without stage %s", stage.Name)
			}
			// The engine sets Passed itself, so its history has to show the steps.
			steps := s.Pipeline.Stages[i]
			if steps.Check != "" && !w.happened[stage.Name+" check_passed"] || steps.HealthyFor != "" && !w.happened[stage.Name+" healthy"] {
				w.broken("stage %s passed without its check or its healthy period", stage.Name)
			}
		}
		return
	}
	if w.touched {
		return
	}
	for i, before := range w.before {
		if before == (container{}) || s.Stages[i].Passed {
			continue // Never deployed to, or it holds an image that passed.
		}
		if now := w.hosts[i].now; now.image != before.image {
			w.broken("%s left stage %s with %s, not the %s it ran before", s.Status, s.Stages[i].Name, now.image[7:9], before.image[7:9])
		}
	}
}

func (w *world) pass() {
	w.now = w.now.Add(time.Duration(5+w.random.IntN(10)) * time.Second)
	if w.chance(1) { // the controller was down
		w.now = w.now.Add(time.Duration(w.random.IntN(180)) * time.Minute)
		next, events := Reconcile(w.release, w.release.Enrollment, w.now)
		w.keep(next, events)
	}
	w.deliver()
	w.settle()
	w.accidents()
	w.people()

	next, events, wake := Tick(w.release, w.now)
	w.keep(next, events)
	if !wake || w.chance(5) {
		return
	}
	leased, instruction, err := DecideClaim(w.release, w.release.Enrollment, w.now)
	if err != nil || instruction == nil {
		w.broken("a woken Worker found nothing to do: %v", err)
	}
	w.keep(leased, nil)
	r := w.work(instruction)
	if w.chance(5) {
		w.note("a report was lost")
		return
	}
	if w.last != nil && w.chance(10) {
		if _, _, err := DecideReport(w.release, *w.last, Inputs{Now: w.now, NewID: w.id()}); code(err) != "stale_claim" {
			w.broken("an old report was accepted: %v", err)
		}
	}
	w.last = &r
	next, events, err = DecideReport(w.release, r, Inputs{Now: w.now.Add(time.Second), NewID: w.id()})
	if err != nil {
		w.broken("a report was refused: %v %+v", err, r)
	}
	w.keep(next, events)
}

var pipelines = []string{
	`{"pipeline":"p","stage":[{"name":"dev","check":"image"},{"name":"prod","approval":"platform-owner","healthy_for":"5m"}]}`,
	`{"pipeline":"p","stage":[{"name":"dev","check":"image","healthy_for":"1m"},{"name":"qa","healthy_for":"2m"},{"name":"prod","approval":"platform-owner"}]}`,
	`{"pipeline":"p","stage":[{"name":"prod","approval":"platform-owner","check":"image","healthy_for":"90s"}]}`,
	`{"pipeline":"p","stage":[{"name":"dev"}]}`,
}

func simulate(t *testing.T, seed uint64) State {
	random := rand.New(rand.NewPCG(seed, 1))
	raw := []byte(pipelines[random.IntN(len(pipelines))])
	project, err := pipeline.DecodeProject(raw)
	if err != nil {
		t.Fatal(err)
	}
	e := Enrollment{Pipeline: "p", Digest: digest("e"), DeploySeconds: map[string]int64{}}
	w := &world{t: t, random: random, now: start, approved: map[string]bool{}, happened: map[string]bool{}, history: []string{fmt.Sprintf("seed %d: %s", seed, raw)}}
	for _, stage := range project.Stages {
		fixed := func(value string) *pipeline.Rule {
			if value == "" {
				return nil
			}
			return &pipeline.Rule{Value: value}
		}
		e.Template.Stages = append(e.Template.Stages, pipeline.TemplateStage{Name: stage.Name,
			Approval: fixed(stage.Approval), Check: fixed(stage.Check), HealthyFor: fixed(stage.HealthyFor)})
		e.DeploySeconds[stage.Name] = 900
		h := &modelHost{changes: map[string]*change{}}
		h.now = container{h.name(), "before", digest("a"), start, random.IntN(5) > 0, false}
		w.hosts, w.before = append(w.hosts, h), append(w.before, container{})
	}
	in := submission()
	in.Pipeline = project
	s, events, problems := Admit(in, e, releaseID, w.id(), start)
	if problems != nil {
		t.Fatal(problems)
	}
	w.release = s
	w.note("%s", types(events))
	for i := 0; i < 400 && w.release.Open(); i++ {
		w.calm = i >= 200
		w.pass()
	}
	w.now = w.now.Add(time.Minute)
	w.deliver()
	if w.release.Open() {
		w.broken("still %s in %s after 200 passes without a fault", w.release.Status, w.release.Step)
	}
	return w.release
}

func TestRandomReleases(t *testing.T) {
	ends := map[Status]int{}
	for seed := range uint64(5000) {
		ends[simulate(t, seed).Status]++
	}
	t.Log(ends)
	for _, status := range []Status{Completed, Failed, Cancelled} {
		if ends[status] < 100 {
			t.Errorf("only %d releases ended %s, so the simulation proves little about them", ends[status], status)
		}
	}
}
