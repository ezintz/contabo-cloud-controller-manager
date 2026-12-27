package fence_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi/fakeapitest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

const wholeFence = "record intent a, stop a, taint a"

func TestHealthyClusterIsLeftAlone(t *testing.T) {
	w := newWorld(t, 3)
	w.run(time.Hour)
	if len(w.done) != 0 {
		t.Errorf("done: %v", w.done)
	}
	w.wantAlerts()
}

func TestNodeOff(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.change("a", func(s *power.MemoryServer) { s.State = fence.PowerStopped })
	w.run(20 * time.Minute)
	w.wantChanges(wholeFence)
	w.wantAlerts()
}

func TestNodeCutOffButStillRunning(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.run(9*time.Minute + 50*time.Second)
	if len(w.done) != 0 {
		t.Fatalf("done before the delay was over: %v", w.done)
	}
	w.runUntil(fence.ActionStop)
	stopped := w.now
	w.runUntil(fence.ActionTaint)
	if took := w.now.Sub(stopped); took < 15*time.Second || took > time.Minute {
		t.Errorf("the taint came %s after the stop, want two readings 15s apart and little more", took)
	}
	if w.memory.State(101) != fence.PowerStopped {
		t.Error("the server is not off")
	}
	w.wantChanges(wholeFence)
	w.wantAlerts()
}

// The two nodes left cannot reach each other: seen from one of them, two of
// three are lost. The API server there cannot write either, but the decision
// must not depend on that.
func TestOtherTwoCutOffFromEachOther(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.lose("c")
	w.readOnly = true
	w.run(time.Hour)
	if len(w.done) != 0 || len(w.memory.Stops()) != 0 {
		t.Errorf("done: %v", w.done)
	}
	if !strings.Contains(w.last.Reason, "only 1 of 3 configured nodes are Ready") {
		t.Errorf("reason: %s", w.last.Reason)
	}
}

// A cut-off API server can go on showing a healthy majority for a while. The
// intent can then not be written, and without it nothing is stopped.
func TestNoMajorityForTheIntent(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.readOnly = true
	w.run(time.Hour)
	if w.last.Action != fence.ActionRecordIntent {
		t.Errorf("last: %+v", w.last)
	}
	w.wantChanges("")
	if len(w.memory.Stops()) != 0 {
		t.Error("a server was stopped")
	}
}

// Losing the majority after the intent holds back the stop as well.
func TestNoMajorityForTheStop(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.runUntil(fence.ActionRecordIntent)
	w.readOnly = true
	w.run(time.Hour)
	if len(w.memory.Stops()) != 0 {
		t.Error("a server was stopped")
	}
}

func TestContaboDown(t *testing.T) {
	down := func(s *power.MemoryServer) { s.Down = true }
	up := func(s *power.MemoryServer) { s.Down = false }
	for _, test := range []struct {
		name  string
		until fence.Action // when Contabo goes down
		want  string
	}{
		{"before the intent", "", ""},
		{"after the intent", fence.ActionRecordIntent, "record intent a, stop a"},
		{"after the stop", fence.ActionStop, "record intent a, stop a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			if test.until != "" {
				w.runUntil(test.until)
			}
			w.change("a", down)
			before := len(w.done)
			gaveUp := false
			for range 400 {
				gaveUp = w.step().GiveUpLeading || gaveUp
				w.now = w.now.Add(4 * time.Second)
			}
			w.wantChanges(test.want)
			if !w.alerts[fence.AlertPowerBackend] {
				t.Error("nobody was told")
			}
			if !gaveUp {
				t.Error("leadership was not given up")
			}
			if tries := len(w.done) - before; tries > 6 {
				t.Errorf("%d calls, want pauses between them and an end", tries)
			}

			w.change("a", up)
			w.newLeader("c")
			w.runUntil(fence.ActionTaint)
		})
	}
}

func TestPausesBetweenFailedCallsGrow(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.change("a", func(s *power.MemoryServer) { s.Down = true })
	w.now = w.now.Add(10 * time.Minute)
	var gaps []time.Duration
	var last time.Time
	for !w.last.GiveUpLeading {
		if w.step().Action == fence.ActionConfirm {
			if !last.IsZero() {
				gaps = append(gaps, w.now.Sub(last))
			}
			last = w.now
			continue
		}
		w.now = w.now.Add(w.last.Again)
	}
	if got := fmt.Sprint(gaps); got != "[16s 31s 1m1s 2m1s]" {
		t.Errorf("gaps: %v", got)
	}
}

func TestContaboSlow(t *testing.T) {
	w, fake := contaboWorld(t)
	w.backend.(*power.Contabo).Timeout = 300 * time.Millisecond
	w.lose("a")
	w.runUntil(fence.ActionStop)
	fake.Break("retrieveInstance", fakeapi.Fault{Delay: time.Minute})
	w.run(3 * time.Minute)
	w.wantChanges("record intent a, stop a")
	w.wantAlerts(fence.AlertPowerBackend)

	fake.Break("retrieveInstance", fakeapi.Fault{})
	w.newLeader("c")
	w.runUntil(fence.ActionTaint)
}

func TestAnswersThatMakeNoSense(t *testing.T) {
	for name, spoil := range map[string]func(*power.MemoryServer){
		"status unknown": func(s *power.MemoryServer) { s.State = fence.PowerOther },
		"404":            func(s *power.MemoryServer) { s.State = fence.PowerNotFound },
		"wrong IP":       func(s *power.MemoryServer) { s.Server.Address = server(99).Address },
	} {
		t.Run(name+" before the intent", func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			w.change("a", spoil)
			w.run(time.Hour)
			w.wantChanges("")
			w.wantAlerts(fence.AlertPowerStatus)
			if len(w.memory.Stops()) != 0 {
				t.Error("a server was stopped")
			}
		})
		t.Run(name+" after the stop", func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			w.runUntil(fence.ActionStop)
			w.change("a", spoil)
			w.run(time.Hour)
			w.wantChanges("record intent a, stop a")
			w.wantAlerts(fence.AlertPowerStatus, fence.AlertNotStopping)
		})
	}
}

func TestAnswerThatMakesNoSenseBetweenIntentAndStop(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.runUntil(fence.ActionRecordIntent)
	w.power["a"] = fence.PowerReport{At: w.now, State: fence.PowerWrongServer}
	w.step()
	w.wantChanges("record intent a, close a")
	w.wantAlerts(fence.AlertPowerStatus)
}

func TestStopThatNeverWorks(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.change("a", func(s *power.MemoryServer) { s.Deaf = true })
	w.runUntil(fence.ActionStop)
	w.run(4*time.Minute + 45*time.Second)
	w.wantAlerts()
	if n := w.count(fence.ActionStop); n < 4 || n > 6 {
		t.Errorf("%d stops in five minutes, want about one a minute", n)
	}
	w.run(time.Hour)
	w.wantAlerts(fence.AlertNotStopping)
	if w.count(fence.ActionTaint) != 0 || w.nodes["a"].OutOfService {
		t.Error("a running server got the taint")
	}
}

func TestOneReadingOfStoppedIsNotEnough(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.runUntil(fence.ActionStop)
	w.runUntil(fence.ActionConfirm)
	w.step() // records the first reading
	w.change("a", func(s *power.MemoryServer) { s.State, s.Deaf = fence.PowerRunning, true })
	w.run(time.Hour)
	if w.count(fence.ActionTaint) != 0 {
		t.Error("tainted after a single reading")
	}
}

// Stopped, running, stopped: the first reading says nothing about the third.
func TestReadingsOfStoppedMustFollowEachOther(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.runUntil(fence.ActionStop)
	state := func(s fence.PowerState) { w.change("a", func(m *power.MemoryServer) { m.State = s }) }
	w.runUntil(fence.ActionConfirm)
	w.step() // records the first reading
	state(fence.PowerRunning)
	w.now = w.now.Add(20 * time.Second)
	w.step() // reads "running"
	state(fence.PowerStopped)
	before := w.count(fence.ActionConfirm)
	w.runUntil(fence.ActionTaint)
	if n := w.count(fence.ActionConfirm) - before; n < 2 {
		t.Errorf("tainted after %d readings since the server was off again, want two", n)
	}
}

// The status was read as "stopped" a moment before the stop was sent.
func TestReadingBeforeTheStopDoesNotCount(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.change("a", func(s *power.MemoryServer) { s.State = fence.PowerStopped })
	w.runUntil(fence.ActionStop)
	d := w.step()
	if d.Action != fence.ActionConfirm || len(d.Set) != 0 {
		t.Errorf("after the stop: %+v, want a new reading", d)
	}
}

func TestConfigurationNamesAnotherServerDuringAFence(t *testing.T) {
	for until, want := range map[fence.Action]string{
		fence.ActionRecordIntent: "record intent a, close a",
		fence.ActionStop:         "record intent a, stop a",
	} {
		t.Run("after "+string(until), func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			w.runUntil(until)
			w.config.Servers["a"] = server(50)
			w.memory.Put(power.MemoryServer{Server: server(50), State: fence.PowerStopped})
			w.step()
			w.wantChanges(want)
			// What was dropped may start anew, for the server now configured;
			// what was stopped stays as it is.
			w.run(time.Minute)
			if until == fence.ActionStop {
				w.wantChanges(want)
			}
		})
	}
}

func TestFlapping(t *testing.T) {
	w := newWorld(t, 3)
	for range 20 {
		w.lose("a")
		w.run(9 * time.Minute)
		w.set("a", fence.ReadyTrue)
		w.run(30 * time.Second)
	}
	if len(w.done) != 0 {
		t.Errorf("done: %v", w.done)
	}
}

func TestCooldownAfterAFence(t *testing.T) {
	for _, next := range []string{"a", "c"} {
		t.Run("then "+next, func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			w.runUntil(fence.ActionTaint)
			w.startServer("a")
			w.runUntil(fence.ActionClearTaint)
			cleared := w.now
			w.lose(next)
			w.run(55 * time.Minute)
			w.wantChanges(wholeFence + ", clear taint a")
			w.wantAlerts(fence.AlertCooldown)
			w.runUntil(fence.ActionStop)
			if waited := w.now.Sub(cleared); waited < time.Hour {
				t.Errorf("stopped again after %s", waited)
			}
		})
	}
}

// Whatever the first leader had in memory is gone at every single step, and
// the fence still ends in the same way.
func TestLeaderOnTheLostNode(t *testing.T) {
	w := newWorld(t, 3)
	w.self = "a"
	w.lose("a")
	w.run(30 * time.Minute)
	w.wantChanges("")

	reference := newWorld(t, 3)
	reference.lose("a")
	reference.runUntil(fence.ActionTaint)
	for lostAfter := 1; lostAfter < len(reference.done); lostAfter++ {
		t.Run(fmt.Sprintf("after %d actions", lostAfter), func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			for len(w.done) < lostAfter {
				w.step()
				w.now = w.now.Add(4 * time.Second)
			}
			w.newLeader("c")
			w.runUntil(fence.ActionTaint)
			w.wantChanges(wholeFence)
		})
	}
}

// The first leader wrote that it is about to stop the server, and died.
func TestLeaderLostBetweenWriteAndStop(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.change("a", func(s *power.MemoryServer) { s.Deaf = true })
	w.runUntil(fence.ActionStop)
	w.change("a", func(s *power.MemoryServer) { s.Deaf = false })
	w.newLeader("c")
	w.runUntil(fence.ActionTaint)
	w.wantChanges("record intent a, stop a, stop a, taint a")
}

func TestTwoNodesLost(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.lose("c")
	w.run(3 * time.Hour)
	if len(w.done) != 0 {
		t.Errorf("done: %v", w.done)
	}
}

// Five nodes still have a majority with two lost. They are taken one by one,
// the longest lost first.
func TestTwoOfFiveNodesLost(t *testing.T) {
	w := newWorld(t, 5)
	w.lose("c")
	w.run(time.Minute)
	w.lose("a")
	w.run(3 * time.Hour)
	w.wantChanges("record intent c, stop c, taint c")
}

func TestSecondNodeLostDuringAFence(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.runUntil(fence.ActionStop)
	w.lose("c")
	w.run(time.Hour)
	w.wantChanges("record intent a, stop a")
	w.wantAlerts(fence.AlertHeld)
	w.set("c", fence.ReadyTrue)
	w.runUntil(fence.ActionTaint)
}

func TestPlannedRestart(t *testing.T) {
	for name, announce := range map[string]func(*world){
		"cordoned": func(w *world) { w.nodes["a"].Cordoned = true },
		"paused": func(w *world) {
			w.nodes["a"].Annotations[pauseUntil] = w.now.Add(3 * time.Hour).Format(time.RFC3339)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 3)
			announce(w)
			w.lose("a")
			w.run(2 * time.Hour)
			if len(w.done) != 0 {
				t.Errorf("done: %v", w.done)
			}
			w.wantAlerts()
			if !strings.Contains(w.last.Reason, name) {
				t.Errorf("reason: %s", w.last.Reason)
			}
		})
	}
}

func TestRefused(t *testing.T) {
	for name, test := range map[string]struct {
		arrange func(*world)
		want    fence.Refusal
	}{
		"nothing in the way": {func(*world) {}, ""},
		"cordoned":           {func(w *world) { w.nodes["a"].Cordoned = true }, fence.RefusalCordoned},
		"cordoned in a dry run": {func(w *world) {
			w.config.Enforce, w.nodes["a"].Cordoned = false, true
		}, fence.RefusalDryRun},
		"cordoned, and nobody waits for it": {func(w *world) {
			w.nodes["a"].Cordoned, w.nodes["a"].TerminatingPod = true, false
		}, ""},
		"paused": {func(w *world) {
			w.nodes["a"].Annotations[pauseUntil] = w.now.Add(time.Hour).Format(time.RFC3339)
		}, fence.RefusalPaused},
		"pause that cannot be read":   {func(w *world) { w.nodes["a"].Annotations[pauseUntil] = "tomorrow" }, fence.Refusal(fence.AlertRecord)},
		"not in the list":             {func(w *world) { delete(w.config.Servers, "a") }, fence.RefusalNotConfigured},
		"the controller runs on it":   {func(w *world) { w.newLeader("a") }, fence.RefusalOwnNode},
		"somebody else's taint":       {func(w *world) { w.nodes["c"].OutOfService = true }, fence.RefusalForeignTaint},
		"only two of five are Ready":  {func(w *world) { w.set("d", fence.ReadyFalse); w.set("e", fence.ReadyFalse) }, fence.RefusalTooFewReady},
		"soon after the last fence":   {func(w *world) { w.nodes["c"].Annotations[ended] = w.now.Format(time.RFC3339) }, fence.Refusal(fence.AlertCooldown)},
		"Contabo answers for another": {func(w *world) { w.change("a", func(s *power.MemoryServer) { s.State = fence.PowerWrongServer }) }, fence.Refusal(fence.AlertPowerStatus)},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 5)
			w.lose("a")
			test.arrange(w)
			w.run(9*time.Minute + 50*time.Second)
			if len(w.last.Refused) != 0 {
				t.Errorf("refused before the delay was over: %v", w.last.Refused)
			}
			w.run(time.Minute)
			if got := w.last.Refused["a"]; got != test.want || (test.want == "") != (len(w.last.Refused) == 0) {
				t.Errorf("refused: %v, want %q", w.last.Refused, test.want)
			}
		})
	}
}

// Every decision is about node a here, whose fence is open.
func TestRefusedWhileAnotherFenceIsOpen(t *testing.T) {
	w := newWorld(t, 5)
	w.lose("a")
	w.runUntil(fence.ActionTaint)
	w.lose("c")
	w.run(11 * time.Minute)
	if got := fmt.Sprint(w.last.Refused); got != "map[c:other-fence]" {
		t.Errorf("refused: %s", got)
	}
	w.nodes["c"].Cordoned = true
	w.step()
	if got := fmt.Sprint(w.last.Refused); got != "map[c:cordoned]" {
		t.Errorf("refused: %s", got)
	}
}

func pausedUntil(at time.Time) func(*world) {
	return func(w *world) { w.nodes["a"].Annotations[pauseUntil] = at.Format(time.RFC3339) }
}

// Whoever takes the mark away early, while the server still starts, must not
// see it switched off for the time it was silent under the mark.
func TestLostNodeGetsTimeAfterAMark(t *testing.T) {
	cordon := func(w *world) { w.nodes["a"].Cordoned = true }
	uncordon := func(w *world) { w.nodes["a"].Cordoned = false }
	resume := func(w *world) { delete(w.nodes["a"].Annotations, pauseUntil) }
	for name, play := range map[string]func(w *world){
		"cordon": func(w *world) {
			cordon(w)
			w.lose("a")
			w.run(30 * time.Minute)
			uncordon(w)
		},
		"cordoned when it was already lost": func(w *world) {
			w.lose("a")
			w.run(9 * time.Minute)
			cordon(w)
			w.run(30 * time.Minute)
			uncordon(w)
		},
		"pause taken away": func(w *world) {
			pausedUntil(w.now.Add(3 * time.Hour))(w)
			w.lose("a")
			w.run(30 * time.Minute)
			resume(w)
		},
		"pause set to a time long ago": func(w *world) {
			pausedUntil(w.now.Add(3 * time.Hour))(w)
			w.lose("a")
			w.run(30 * time.Minute)
			pausedUntil(w.now.Add(-24 * time.Hour))(w)
		},
		"pause that cannot be read, taken away": func(w *world) {
			w.nodes["a"].Annotations[pauseUntil] = "tomorrow"
			w.lose("a")
			w.run(30 * time.Minute)
			resume(w)
		},
		// Nothing about the Node changes at that moment.
		"pause runs out": func(w *world) {
			pausedUntil(w.now.Add(30 * time.Minute))(w)
			w.lose("a")
			w.run(30 * time.Minute)
		},
		"pause runs out and another copy leads": func(w *world) {
			pausedUntil(w.now.Add(30 * time.Minute))(w)
			w.lose("a")
			w.run(30 * time.Minute)
			w.newLeader("c")
		},
		"both, and the cordon goes last": func(w *world) {
			cordon(w)
			pausedUntil(w.now.Add(30 * time.Minute))(w)
			w.lose("a")
			w.run(40 * time.Minute)
			uncordon(w)
		},
		"both, and the pause goes last": func(w *world) {
			cordon(w)
			pausedUntil(w.now.Add(40 * time.Minute))(w)
			w.lose("a")
			w.run(30 * time.Minute)
			uncordon(w)
			w.run(10 * time.Minute)
		},
		"again and again": func(w *world) {
			w.lose("a")
			w.run(9 * time.Minute)
			for range 5 {
				cordon(w)
				w.run(time.Minute)
				uncordon(w)
				w.run(4 * time.Minute)
			}
			cordon(w)
			w.run(time.Minute)
			uncordon(w)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 3)
			play(w)
			lifted := w.now
			w.run(4*time.Minute + 50*time.Second)
			w.wantChanges("")
			w.wantLastRefusal(fence.RefusalResumeDelay)
			if !strings.Contains(w.last.Reason, "cordon or pause ended") {
				t.Errorf("reason: %s", w.last.Reason)
			}
			w.runUntil(fence.ActionStop)
			if after := w.now.Sub(lifted); after < 5*time.Minute || after > 6*time.Minute {
				t.Errorf("stopped %s after the mark was gone", after)
			}
			w.runUntil(fence.ActionTaint)
			w.wantChanges(wholeFence)
		})
	}
	t.Run("and nothing happens when it comes back in that time", func(t *testing.T) {
		w := newWorld(t, 3)
		cordon(w)
		w.lose("a")
		w.run(30 * time.Minute)
		uncordon(w)
		w.run(4 * time.Minute)
		w.startServer("a")
		w.run(time.Hour)
		w.wantChanges("")
		w.wantAlerts()
	})
	t.Run("as long as configured", func(t *testing.T) {
		w := newWorld(t, 3)
		w.config.Timing.ResumeDelay = 20 * time.Minute
		cordon(w)
		w.lose("a")
		w.run(30 * time.Minute)
		uncordon(w)
		w.run(19 * time.Minute)
		w.wantChanges("")
		w.runUntil(fence.ActionTaint)
	})
}

// The mark belonged to work that was over: the node was back before it was lost
// again.
func TestMarkLiftedWhileTheNodeWasThere(t *testing.T) {
	for name, play := range map[string]func(w *world){
		"cordon": func(w *world) {
			w.nodes["a"].Cordoned = true
			w.run(10 * time.Minute)
			w.nodes["a"].Cordoned = false
		},
		"pause that ran out": func(w *world) {
			pausedUntil(w.now.Add(10 * time.Minute))(w)
			w.run(10 * time.Minute)
		},
		"lifted while it was lost, and it came back": func(w *world) {
			w.nodes["a"].Cordoned = true
			w.lose("a")
			w.run(10 * time.Minute)
			w.nodes["a"].Cordoned = false
			w.run(10 * time.Second)
			w.startServer("a")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 3)
			w.config.Timing.Delay = time.Minute // shorter than the wait that must not apply
			play(w)
			w.run(30 * time.Second)
			w.lose("a")
			lost := w.now
			w.runUntil(fence.ActionStop)
			if after := w.now.Sub(lost); after < time.Minute || after > 90*time.Second {
				t.Errorf("stopped after %s", after)
			}
		})
	}
}

// A fence was opened and nothing stopped yet, so it is dropped and begins anew
// after the wait.
func TestMarkEndsBeforeTheFirstStop(t *testing.T) {
	for name, play := range map[string]func(w *world) (ended time.Time){
		"the end of the fence could not be written during the cordon": func(w *world) time.Time {
			w.nodes["a"].Cordoned, w.readOnly = true, true
			w.run(20 * time.Minute)
			w.nodes["a"].Cordoned, w.readOnly = false, false
			return w.now
		},
		"nobody led while a pause ran out": func(w *world) time.Time {
			end := w.now.Add(30 * time.Minute)
			pausedUntil(end)(w)
			w.now = end.Add(10 * time.Second)
			w.newLeader("c")
			return end
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			w.runUntil(fence.ActionRecordIntent)
			ended := play(w)
			w.runUntil(fence.ActionStop)
			if after := w.now.Sub(ended); after < 5*time.Minute || after > 6*time.Minute {
				t.Errorf("stopped %s after the mark was gone", after)
			}
			w.wantChanges("record intent a, close a, record intent a, stop a")
		})
	}
}

// The server is off, so waiting would only keep its pods from moving.
func TestMarkDuringAFenceDoesNotDelayTheTaint(t *testing.T) {
	for name, mark := range marksOnA {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			w.runUntil(fence.ActionStop)
			mark.set(w)
			w.run(10 * time.Minute)
			mark.lift(w)
			lifted := w.now
			w.runUntil(fence.ActionTaint)
			if after := w.now.Sub(lifted); after > 90*time.Second {
				t.Errorf("the taint came %s after the mark was gone", after)
			}
			w.wantChanges(wholeFence)
		})
	}
}

// Contabo says that the server runs. Somebody may have started it under the
// mark, and it still boots.
func TestMarkDuringAFenceDelaysTheNextStop(t *testing.T) {
	stoppedAndMarked := func(t *testing.T, set func(*world)) *world {
		w := newWorld(t, 3)
		w.lose("a")
		w.runUntil(fence.ActionStop)
		set(w)
		w.run(10 * time.Minute)
		w.change("a", func(s *power.MemoryServer) { s.State = fence.PowerRunning })
		w.run(time.Minute)
		return w
	}
	for name, mark := range marksOnA {
		t.Run(name, func(t *testing.T) {
			w := stoppedAndMarked(t, mark.set)
			mark.lift(w)
			lifted := w.now
			w.runUntil(fence.ActionStop)
			if after := w.now.Sub(lifted); after < 5*time.Minute || after > 6*time.Minute {
				t.Errorf("stopped again %s after the mark was gone", after)
			}
			w.runUntil(fence.ActionTaint)
			w.wantChanges("record intent a, stop a, stop a, taint a")
		})
		t.Run(name+", and it comes back", func(t *testing.T) {
			w := stoppedAndMarked(t, mark.set)
			mark.lift(w)
			w.run(4 * time.Minute)
			w.startServer("a")
			w.run(30 * time.Minute)
			w.wantChanges("record intent a, stop a, close a")
		})
	}
}

var marksOnA = map[string]struct{ set, lift func(w *world) }{
	"cordon": {func(w *world) { w.nodes["a"].Cordoned = true }, func(w *world) { w.nodes["a"].Cordoned = false }},
	"pause":  {func(w *world) { pausedUntil(w.now.Add(time.Hour))(w) }, func(w *world) { delete(w.nodes["a"].Annotations, pauseUntil) }},
}

// What a copy remembers about marks ends with its leadership. The next one does
// not know of a cordon that is already gone; docs/lost-nodes.md says so.
func TestNextCopyDoesNotKnowOfACordon(t *testing.T) {
	w := newWorld(t, 3)
	w.nodes["a"].Cordoned = true
	w.lose("a")
	w.run(30 * time.Minute)
	w.nodes["a"].Cordoned = false
	w.run(time.Minute)
	w.wantChanges("")
	w.newLeader("c")
	w.run(time.Minute)
	w.wantChanges(wholeFence)
}

// The first moment Go knows is a time like any other, and long over.
func TestPauseUntilTheYearOne(t *testing.T) {
	w := newWorld(t, 3)
	w.nodes["a"].Annotations[pauseUntil] = "0001-01-01T00:00:00Z"
	w.lose("a")
	w.run(12 * time.Minute)
	w.wantChanges(wholeFence)
	w.wantAlerts()
}

func TestPauseThatCannotBeRead(t *testing.T) {
	w := newWorld(t, 3)
	w.nodes["a"].Annotations[pauseUntil] = "tomorrow"
	w.lose("a")
	w.run(time.Hour)
	w.wantChanges("")
	w.wantAlerts(fence.AlertRecord)
}

func TestPersonStepsInDuringAFence(t *testing.T) {
	for until, want := range map[fence.Action]string{
		fence.ActionRecordIntent: "record intent a, close a",
		fence.ActionStop:         "record intent a, stop a",
	} {
		t.Run("after "+string(until), func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			w.runUntil(until)
			w.nodes["a"].Cordoned = true
			w.run(time.Hour)
			w.wantChanges(want)
		})
	}
}

func TestServerReturnsByItself(t *testing.T) {
	fenced := func(t *testing.T) *world {
		w := newWorld(t, 3)
		w.lose("a")
		w.runUntil(fence.ActionTaint)
		w.run(5 * time.Minute)
		return w
	}
	t.Run("all three conditions hold", func(t *testing.T) {
		w := fenced(t)
		w.startServer("a")
		back := w.now
		w.runUntil(fence.ActionClearTaint)
		if waited := w.now.Sub(back); waited < 2*time.Minute || waited > 3*time.Minute {
			t.Errorf("cleared after %s", waited)
		}
		w.wantAlerts()
		if n := w.nodes["a"]; n.OutOfService || len(n.Annotations) != 1 || n.Annotations[ended] == "" {
			t.Errorf("node afterwards: %+v", n)
		}
	})
	for name, spoil := range map[string]func(*world){
		"same boot id": func(w *world) { w.nodes["a"].BootID = "a-boot-1" },
		"no boot id":   func(w *world) { w.nodes["a"].BootID = "" },
		"not running at Contabo": func(w *world) {
			w.change("a", func(s *power.MemoryServer) { s.State = fence.PowerStopped })
		},
		"unknown at Contabo": func(w *world) {
			w.change("a", func(s *power.MemoryServer) { s.State = fence.PowerOther })
		},
		"configuration names another server": func(w *world) {
			w.config.Servers["a"] = server(50)
			w.memory.Put(power.MemoryServer{Server: server(50), State: fence.PowerRunning})
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := fenced(t)
			w.startServer("a")
			spoil(w)
			w.run(20 * time.Minute)
			w.wantChanges(wholeFence)
			if !w.alerts[fence.AlertReturn] {
				t.Error("nobody was told")
			}
		})
	}
	t.Run("never Ready for two minutes", func(t *testing.T) {
		w := fenced(t)
		w.startServer("a")
		for range 10 {
			w.set("a", fence.ReadyTrue)
			w.run(100 * time.Second)
			w.set("a", fence.ReadyUnknown)
			w.run(time.Minute)
		}
		w.wantChanges(wholeFence)
	})
}

func TestNodeReturnsWithoutATaint(t *testing.T) {
	t.Run("before the stop", func(t *testing.T) {
		w := newWorld(t, 3)
		w.lose("a")
		w.runUntil(fence.ActionRecordIntent)
		w.set("a", fence.ReadyTrue)
		w.run(time.Hour)
		w.wantChanges("record intent a, close a")
		if w.nodes["a"].Annotations[ended] != "" {
			t.Error("a cooldown started although nothing was stopped")
		}
	})
	t.Run("after a stop that did nothing", func(t *testing.T) {
		w := newWorld(t, 3)
		w.lose("a")
		w.change("a", func(s *power.MemoryServer) { s.Deaf = true })
		w.runUntil(fence.ActionStop)
		w.set("a", fence.ReadyTrue)
		w.run(time.Hour)
		w.wantChanges("record intent a, stop a, close a")
		if w.nodes["a"].Annotations[ended] == "" {
			t.Error("no cooldown after a stop")
		}
	})
}

func TestTaintNeverRemoved(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.runUntil(fence.ActionTaint)
	w.run(59 * time.Minute)
	w.wantAlerts()
	w.run(2 * time.Minute)
	w.wantAlerts(fence.AlertTaintStays)
	w.run(5 * time.Hour)
	w.wantChanges(wholeFence)
}

func TestNodeNotInTheList(t *testing.T) {
	w := newWorld(t, 4)
	delete(w.config.Servers, "a")
	w.lose("a")
	w.run(time.Hour)
	if len(w.done) != 0 {
		t.Errorf("done: %v", w.done)
	}
}

func TestNothingIsStuck(t *testing.T) {
	for name, free := range map[string]func(*fence.Node){
		"no pod":    func(n *fence.Node) { n.TerminatingPod = false },
		"no volume": func(n *fence.Node) { n.VolumeAttachment = false },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			free(w.nodes["a"])
			w.run(time.Hour)
			if len(w.done) != 0 {
				t.Errorf("done: %v", w.done)
			}
		})
	}
}

func TestReadyFalseIsNotLost(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.set("a", fence.ReadyFalse)
	w.run(time.Hour)
	if len(w.done) != 0 {
		t.Errorf("done: %v", w.done)
	}
}

func TestSinceWhenIsNotKnown(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.nodes["a"].ReadySince = time.Time{}
	w.run(time.Hour)
	if len(w.done) != 0 {
		t.Errorf("done: %v", w.done)
	}
}

func TestSomebodyElseSetTheTaint(t *testing.T) {
	for _, tainted := range []string{"a", "c"} {
		w := newWorld(t, 4)
		w.lose("a")
		w.nodes[tainted].OutOfService = true
		w.run(time.Hour)
		if len(w.done) != 0 {
			t.Errorf("taint on %s; done: %v", tainted, w.done)
		}
	}
	t.Run("during the fence", func(t *testing.T) {
		w := newWorld(t, 3)
		w.lose("a")
		w.runUntil(fence.ActionStop)
		w.nodes["a"].OutOfService = true
		w.run(time.Hour)
		w.wantChanges("record intent a, stop a")
		w.wantAlerts(fence.AlertRecord)
	})
}

func TestSomebodyRemovedTheTaint(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.runUntil(fence.ActionTaint)
	w.nodes["a"].OutOfService = false
	w.run(30 * time.Minute)
	w.wantChanges(wholeFence + ", close a")
}

func TestDamagedRecord(t *testing.T) {
	for name, damage := range map[string]func(*world){
		"no start":       func(w *world) { delete(w.nodes["a"].Annotations, started) },
		"no time":        func(w *world) { w.nodes["a"].Annotations[started] = "x" },
		"in the future":  func(w *world) { w.nodes["a"].Annotations[started] = "2030-01-01T00:00:00Z" },
		"second fence":   func(w *world) { w.nodes["c"].Annotations[started] = w.now.Format(time.RFC3339) },
		"impossible end": func(w *world) { w.nodes["a"].Annotations = map[string]string{ended: "x"} },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			w.runUntil(fence.ActionRecordIntent)
			damage(w)
			w.run(time.Hour)
			w.wantChanges("record intent a")
			w.wantAlerts(fence.AlertRecord)
		})
	}
}

// A kubelet can write a complete record on its own Node. The server must still
// be read as stopped by the controller itself.
func TestForgedRecordDoesNotLeadToATaint(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	w.runUntil(fence.ActionStop)
	w.change("a", func(s *power.MemoryServer) { s.State, s.Deaf = fence.PowerRunning, true })
	w.now = w.now.Add(20 * time.Second)
	w.nodes["a"].Annotations[fence.AnnotationPrefix+"fence-stopped-seen"] = w.now.Add(-16 * time.Second).Format(time.RFC3339Nano)
	w.newLeader("c")
	w.run(time.Hour)
	if w.count(fence.ActionTaint) != 0 {
		t.Error("the taint was set on the word of the annotations")
	}
}

func TestConfigurationThatCannotBeUsed(t *testing.T) {
	for name, spoil := range map[string]func(*world){
		"same id twice": func(w *world) {
			w.config.Servers["c"] = fence.Server{InstanceID: 101, Address: server(3).Address}
		},
		"same address twice": func(w *world) {
			w.config.Servers["c"] = fence.Server{InstanceID: 103, Address: server(1).Address}
		},
		"no address":         func(w *world) { w.config.Servers["c"] = fence.Server{InstanceID: 103} },
		"no id":              func(w *world) { w.config.Servers["c"] = fence.Server{Address: server(3).Address} },
		"negative wait":      func(w *world) { w.config.Timing.Delay = -time.Second },
		"own node not known": func(w *world) { w.self = "" },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, 3)
			w.lose("a")
			spoil(w)
			w.run(time.Hour)
			w.wantChanges("")
			w.wantAlerts(fence.AlertConfig)
		})
	}
}

func TestDryRunIsTheDefault(t *testing.T) {
	w := newWorld(t, 3)
	w.config.Enforce = fence.Config{}.Enforce
	w.lose("a")
	w.run(time.Hour)
	w.wantChanges("")
	if w.last.Would != fence.ActionRecordIntent || len(w.memory.Stops()) != 0 {
		t.Errorf("last: %+v", w.last)
	}
	if w.count(fence.ActionConfirm) == 0 {
		t.Error("the configured server was never looked at")
	}
}

func TestDryRunOutlivesAContaboOutage(t *testing.T) {
	w := newWorld(t, 3)
	w.config.Enforce = false
	w.lose("a")
	w.change("a", func(s *power.MemoryServer) { s.Down = true })
	w.run(time.Hour)
	if w.last.GiveUpLeading {
		t.Error("a dry run gives up leadership")
	}
	w.change("a", func(s *power.MemoryServer) { s.Down = false })
	w.run(3 * time.Minute)
	if w.last.Would != fence.ActionRecordIntent {
		t.Errorf("Contabo answers again, but: %+v", w.last)
	}
}

func TestPhases(t *testing.T) {
	w := newWorld(t, 3)
	w.lose("a")
	var phases []fence.Phase
	see := func() {
		if p := fence.PhaseOf(*w.nodes["a"], w.now); len(phases) == 0 || phases[len(phases)-1] != p {
			phases = append(phases, p)
		}
	}
	for range 400 {
		w.step()
		see()
		w.now = w.now.Add(4 * time.Second)
	}
	w.startServer("a")
	w.runUntil(fence.ActionClearTaint)
	see()
	w.nodes["a"].Annotations[started] = "yesterday"
	see()
	if got := fmt.Sprint(phases); got != "[none opened stopping stopped-seen out-of-service none damaged]" {
		t.Errorf("phases: %s", got)
	}
}

// Collects every state that real fences pass through and asks again in a dry
// run.
func TestDryRunInEveryState(t *testing.T) {
	var states []fence.Input
	collect := func(play func(w *world)) {
		w := newWorld(t, 3)
		w.lose("a")
		play(w)
		states = append(states, w.inputs...)
	}
	collect(func(w *world) {
		w.runUntil(fence.ActionTaint)
		w.run(2 * time.Hour)
		w.startServer("a")
		w.runUntil(fence.ActionClearTaint)
	})
	collect(func(w *world) {
		w.runUntil(fence.ActionRecordIntent)
		w.set("a", fence.ReadyTrue)
		w.runUntil(fence.ActionClose)
	})
	collect(func(w *world) {
		w.change("a", func(s *power.MemoryServer) { s.Down = true })
		w.run(time.Hour)
	})
	collect(func(w *world) {
		w.change("a", func(s *power.MemoryServer) { s.Deaf = true })
		w.run(time.Hour)
	})

	heldBack := map[fence.Action]int{}
	for _, in := range states {
		live := fence.Decide(in)
		in.Config.Enforce = false
		dry := fence.Decide(in)
		if len(dry.Set)+len(dry.Remove) > 0 || dry.GiveUpLeading {
			t.Fatalf("a dry run changes something: %+v", dry)
		}
		switch dry.Action {
		case fence.ActionNothing, fence.ActionAlert, fence.ActionConfirm:
		default:
			t.Fatalf("a dry run acts: %+v", dry)
		}
		if live.GiveUpLeading {
			// A dry run does not give up and asks Contabo again instead.
			continue
		}
		if dry.Action != live.Action {
			if dry.Would != live.Action {
				t.Fatalf("a dry run says %q, but %q would be done", dry.Would, live.Action)
			}
			heldBack[dry.Would]++
		}
	}
	for _, action := range []fence.Action{fence.ActionRecordIntent, fence.ActionStop, fence.ActionConfirm,
		fence.ActionTaint, fence.ActionClearTaint, fence.ActionClose} {
		if heldBack[action] == 0 {
			t.Errorf("no state was tried in which %q is held back", action)
		}
	}
}

// contaboWorld runs the loop over the real client and the stand-in for
// Contabo instead of servers in memory.
func contaboWorld(t *testing.T) (*world, *fakeapi.Server) {
	w := newWorld(t, 3)
	now := func() time.Time { return w.now }
	fake, client := fakeapitest.Start(t, now)
	for _, s := range w.config.Servers {
		fake.AddInstance(s.InstanceID, s.Address.String())
	}
	w.backend, w.memory = &power.Contabo{Client: client, Now: now}, nil
	return w, fake
}

func TestWholeFenceThroughContabosAPI(t *testing.T) {
	w, fake := contaboWorld(t)
	fake.OnStop(101, fakeapi.Step{After: 40 * time.Second, Status: contabo.InstanceStatusStopped})
	w.lose("a")
	w.runUntil(fence.ActionTaint)
	w.wantChanges(wholeFence)
	w.wantAlerts()
	if fake.Status(101) != contabo.InstanceStatusStopped || fake.Status(102) != contabo.InstanceStatusRunning || fake.Status(103) != contabo.InstanceStatusRunning {
		t.Error("the wrong server is off")
	}

	fake.Pass(101, fakeapi.Step{Status: contabo.InstanceStatusRunning})
	w.nodes["a"].BootID = "a-boot-2"
	w.set("a", fence.ReadyTrue)
	w.runUntil(fence.ActionClearTaint)
	if fake.Calls("start")+fake.Calls("restart") != 0 {
		t.Error("the controller switched a server on")
	}
}

// Plays random faults and people against the controller and checks at every
// step what must never happen. Contabo may fail and ignore stops here, but it
// does not lie about a status.
func TestNeverUnsafeUnderRandomFaults(t *testing.T) {
	var stops, taints, clears int
	for seed := range uint64(300) {
		random := rand.New(rand.NewPCG(seed, 1))
		size := 3 + 2*random.IntN(2)
		w := newWorld(t, size)
		boots := map[string]string{}     // boot id when the fence began
		lifted := map[string]time.Time{} // when a lost node's cordon went, as this copy saw it
		var names []string
		for i := range size {
			names = append(names, string(rune('a'+i)))
		}
		for range 3000 {
			name := names[random.IntN(size)]
			n := w.nodes[name]
			switch event := random.IntN(600); {
			case event < 3 && n.Ready == fence.ReadyTrue:
				w.lose(name)
				if random.IntN(2) == 0 {
					w.change(name, func(s *power.MemoryServer) { s.State = fence.PowerStopped })
				}
			case event < 6 && n.Ready == fence.ReadyUnknown:
				if w.memory.State(w.config.Servers[name].InstanceID) == fence.PowerStopped {
					w.startServer(name)
				} else {
					w.set(name, fence.ReadyTrue) // the network is back
				}
			case event == 6:
				n.Cordoned = !n.Cordoned
				if !n.Cordoned && n.Ready == fence.ReadyUnknown {
					lifted[name] = w.now
				}
			case event == 7:
				w.newLeader(name)
				clear(lifted)
			case event == 8:
				w.readOnly = !w.readOnly
			case event == 9:
				w.change(name, func(s *power.MemoryServer) { s.Down = !s.Down })
			case event == 10:
				w.change(name, func(s *power.MemoryServer) { s.Deaf = !s.Deaf })
			}

			before := w.input()
			stopsBefore, writes := len(w.memory.Stops()), !w.readOnly
			d := w.step()
			w.now = w.now.Add(4 * time.Second)
			if len(w.memory.Stops()) > stopsBefore {
				stops++
				if at := lifted[d.Node]; !at.Before(w.nodes[d.Node].ReadySince) && before.Now.Sub(at) < 5*time.Minute {
					t.Fatalf("seed %d: stopped %s %s after its cordon went", seed, d.Node, before.Now.Sub(at))
				}
				ready := 0
				for _, other := range before.Nodes {
					if other.Name == d.Node && (other.Cordoned || other.Ready != fence.ReadyUnknown || other.OutOfService) || other.Name != d.Node && other.OutOfService {
						t.Fatalf("seed %d: stopped %s although %+v", seed, d.Node, other)
					}
					if other.Name != d.Node && other.Ready == fence.ReadyTrue {
						ready++
					}
				}
				if ready < 2 || ready*2 <= size || d.Node == w.self || !writes {
					t.Fatalf("seed %d: stopped %s with %d of %d Ready, running on %s", seed, d.Node, ready, size, w.self)
				}
			}
			if !writes || d.Action == fence.ActionNothing || d.Action == fence.ActionAlert {
				continue
			}
			node, state := w.nodes[d.Node], w.memory.State(w.config.Servers[d.Node].InstanceID)
			switch d.Action {
			case fence.ActionRecordIntent:
				boots[d.Node] = node.BootID
				if at := lifted[d.Node]; !at.Before(node.ReadySince) && before.Now.Sub(at) < 5*time.Minute {
					t.Fatalf("seed %d: fence of %s opened %s after its cordon went", seed, d.Node, before.Now.Sub(at))
				}
			case fence.ActionTaint:
				taints++
				if state != fence.PowerStopped && node.BootID == boots[d.Node] {
					t.Fatalf("seed %d: tainted %s, which has been running all along", seed, d.Node)
				}
			case fence.ActionClearTaint:
				clears++
				if node.BootID == boots[d.Node] || node.Ready != fence.ReadyTrue {
					t.Fatalf("seed %d: cleared %s, which is not back", seed, d.Node)
				}
			}
		}
	}
	t.Logf("%d stops, %d taints, %d taints cleared", stops, taints, clears)
	if stops == 0 || taints == 0 || clears == 0 {
		t.Error("the random runs never got to the interesting part")
	}
}
