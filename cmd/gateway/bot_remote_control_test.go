package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

// ── helpers ───────────────────────────────────────────────────────────────────

// Windows with a fresh balance, so that the scheduler can send an order (protocol 7 and later pay-checks).
func balOf() string     { return fmt.Sprintf(`{"amount":100000,"at":%d}`, time.Now().UnixMilli()) }
func tipB(n int) string { return winBal("tipsport", n, "idle", balOf()) }
func betB() string      { return winBal("betano", 1, "idle", balOf()) }

// readOrderSkip reads the agent's socket until its order (a protocol-11 socket also gets verbose and the like).
func readOrderSkip(t *testing.T, bot *websocket.Conn) botOrderMsg {
	t.Helper()
	for {
		ctx, cancel := contextTimeout(5 * time.Second)
		_, b, err := bot.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("agent read: %v", err)
		}
		var m struct {
			Type  string      `json:"type"`
			Order botOrderMsg `json:"order"`
		}
		if json.Unmarshal(b, &m); m.Type == "order" {
			return m.Order
		}
	}
}

// ctlState expects a controlState with on, mine and can, and returns it (for why, pending, dev).
func (tc *tconn) ctlState(t *testing.T, what string, on, mine, can bool) map[string]any {
	t.Helper()
	v := tc.text(t, what)
	if v["type"] != "controlState" || v["window_id"] != "tipsport-1" || v["on"] != on || v["mine"] != mine || v["can"] != can {
		t.Fatalf("%s: %v, want controlState on=%v mine=%v can=%v", what, v, on, mine, can)
	}
	return v
}

// control expects the agent's {"type":"control"} and returns it.
func (tc *tconn) control(t *testing.T, window string, on bool, what string) map[string]any {
	t.Helper()
	v := tc.text(t, what)
	sid, _ := v["sid"].(string)
	if v["type"] != "control" || v["window_id"] != window || v["on"] != on || !remoteSidRe.MatchString(sid) {
		t.Fatalf("%s: %v, want control %s on=%v", what, v, window, on)
	}
	return v
}

func (r *remoteRig) held(code int64, window string) bool {
	r.bots.mu.Lock()
	defer r.bots.mu.Unlock()
	return r.bots.remoteHeld[code][window]
}

func (r *remoteRig) waitHeld(code int64, window string, want bool) {
	r.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for r.held(code, window) != want {
		if time.Now().After(deadline) {
			r.t.Fatalf("remoteHeld[%d][%s] = %v, want %v", code, window, !want, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *remoteRig) holdCount() int { return r.bots.remote.holdCount() }

// ctlSetup: a protocol-16 agent with its remote socket, one viewer of tipsport-1 on a live stream. The viewer's
// controlState messages are read by the test.
func (r *remoteRig) ctlSetup(windows ...string) (*tconn, *tconn) {
	r.t.Helper()
	if len(windows) == 0 {
		windows = []string{tip1}
	}
	r.botOnline(r.code, 16, true, windows...)
	agent := r.openAgent(r.code)
	v := r.openView("tipsport-1", "")
	v.ctl = true
	agent.view(r.t, "tipsport-1", true, "normal", "view on")
	agent.sendText(r.t, viewStateJSON("tipsport-1", "live"))
	v.state(r.t, "tipsport-1", "live", "", "live")
	v.ctlState(r.t, "first controlState", false, false, true)
	return agent, v
}

func takeMsg(dev string) string { return `{"type":"control","on":true,"dev":"` + dev + `"}` }

func answerOn(sid string) string {
	return fmt.Sprintf(`{"type":"controlState","window_id":"tipsport-1","sid":%q,"on":true}`, sid)
}

func answerOff(sid, why string) string {
	return fmt.Sprintf(`{"type":"controlState","window_id":"tipsport-1","sid":%q,"on":false,"why":%q}`, sid, why)
}

// grant takes control with v and answers it for the agent; returns the sid.
func (r *remoteRig) grant(agent, v *tconn) string {
	r.t.Helper()
	v.sendText(r.t, takeMsg("desktop"))
	c := agent.control(r.t, "tipsport-1", true, "control on")
	sid := c["sid"].(string)
	v.ctlState(r.t, "pending", false, false, true)
	agent.sendText(r.t, answerOn(sid))
	got := v.ctlState(r.t, "granted", true, true, true)
	if got["dev"] != "desktop" {
		r.t.Fatalf("granted: %v", got)
	}
	return sid
}

func validInput(seq int) string {
	return fmt.Sprintf(`{"type":"input","seq":%d,"ts":1000,"events":[{"k":"move","x":0.5,"y":0.25,"f":3,"t":0}]}`, seq)
}

// ── gating and refusals ───────────────────────────────────────────────────────

func TestRemoteControl_GatingOldAgentAndOffline(t *testing.T) {
	t.Run("protocol 15", func(t *testing.T) {
		r := newRemoteRig(t)
		r.botOnline(r.code, 15, true, tip1)
		agent := r.openAgent(r.code)
		v := r.openView("tipsport-1", "")
		v.ctl = true
		agent.view(t, "tipsport-1", true, "normal", "view on")
		agent.sendText(t, viewStateJSON("tipsport-1", "live"))
		v.state(t, "tipsport-1", "live", "", "live")
		v.ctlState(t, "can is false at protocol 15", false, false, false)
		v.sendText(t, takeMsg("desktop"))
		if got := v.ctlState(t, "agent_old", false, false, false); got["why"] != "agent_old" {
			t.Fatalf("refusal: %v", got)
		}
		agent.nothing(t, 200*time.Millisecond, "nothing goes to a protocol-15 agent")
		if r.held(r.codeID, "tipsport-1") || r.holdCount() != 0 {
			t.Fatal("remoteHeld or a record was left")
		}
	})
	t.Run("no remote socket", func(t *testing.T) {
		r := newRemoteRig(t)
		r.botOnline(r.code, 16, true, tip1)
		v := r.openView("tipsport-1", "")
		v.ctl = true
		v.state(t, "tipsport-1", "agent_offline", "", "no remote socket")
		v.ctlState(t, "can is false", false, false, false)
		v.sendText(t, takeMsg("phone"))
		if got := v.ctlState(t, "refused", false, false, false); got["why"] != "agent_offline" {
			t.Fatalf("refusal: %v", got)
		}
		if r.held(r.codeID, "tipsport-1") {
			t.Fatal("remoteHeld left set")
		}
	})
}

func TestRemoteControl_RefusalsInOrder(t *testing.T) {
	refused := func(t *testing.T, r *remoteRig, v *tconn, why string) {
		t.Helper()
		v.sendText(t, takeMsg("desktop"))
		if got := v.ctlState(t, why, false, false, true); got["why"] != why {
			t.Fatalf("refusal: %v, want %s", got, why)
		}
		if r.held(r.codeID, "tipsport-1") || r.holdCount() != 0 {
			t.Fatalf("%s: remoteHeld or a record was left", why)
		}
	}
	t.Run("order", func(t *testing.T) {
		r := newRemoteRig(t)
		bot := r.botOnline(r.code, 16, true, tipB(1), betB())
		agent := r.openAgent(r.code)
		v := r.openView("tipsport-1", "")
		v.ctl = true
		agent.view(t, "tipsport-1", true, "normal", "view on")
		agent.sendText(t, viewStateJSON("tipsport-1", "live"))
		v.state(t, "tipsport-1", "live", "", "live")
		v.ctlState(t, "first", false, false, true)
		postOrderOK(t, r.srv, r.token, tipBetOrder("k1"))
		readOrderSkip(t, bot)
		refused(t, r, v, "order")
	})
	t.Run("window command", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		_ = agent
		r.bots.mu.Lock()
		r.bots.commands["c1"] = &pendingCommand{userID: r.uid, codeID: r.codeID, windowID: "tipsport-1", action: "restart"}
		r.bots.mu.Unlock()
		refused(t, r, v, "window_command")
	})
	t.Run("busy", func(t *testing.T) {
		r := newRemoteRig(t)
		_, v := r.ctlSetup()
		r.postProto(r.code, 16, win("tipsport", 1, "busy"))
		refused(t, r, v, "busy")
	})
	t.Run("logging in", func(t *testing.T) {
		r := newRemoteRig(t)
		_, v := r.ctlSetup()
		r.postProto(r.code, 16, win("tipsport", 1, "logging_in"))
		refused(t, r, v, "login")
	})
	t.Run("not live", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		agent.sendText(t, viewStateJSON("tipsport-1", "hidden"))
		v.state(t, "tipsport-1", "hidden", "", "hidden")
		refused(t, r, v, "not_live")
	})
	t.Run("other hold, own agent", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup(tip1, win("tipsport", 2, "idle"))
		r.grant(agent, v)
		v2 := r.openView("tipsport-2", "")
		v2.ctl = true
		agent.view(t, "tipsport-2", true, "normal", "view on tipsport-2")
		agent.sendText(t, viewStateJSON("tipsport-2", "live"))
		v2.state(t, "tipsport-2", "live", "", "live")
		if m := v2.text(t, "first"); m["on"] != false || m["can"] != true {
			t.Fatalf("%v", m)
		}
		v2.sendText(t, takeMsg("desktop"))
		if m := v2.text(t, "refused"); m["why"] != "other_hold" || m["on"] != false {
			t.Fatalf("refusal: %v", m)
		}
		if r.held(r.codeID, "tipsport-2") {
			t.Fatal("tipsport-2 left held")
		}
		if !r.held(r.codeID, "tipsport-1") {
			t.Fatal("tipsport-1 must stay held")
		}
	})
	t.Run("other hold, another agent of the same user", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		r.grant(agent, v)
		code2, id2 := newBotCode(t, r.srv, r.token, "Second PC")
		r.botOnline(code2, 16, true, tip1)
		agent2 := r.openAgent(code2)
		conn, status, err := dial(t, r.srv, viewPath(id2, "tipsport-1", ""), r.viewHeader(r.token))
		if err != nil {
			t.Fatalf("view: %d %v", status, err)
		}
		v2 := newTConn(t, conn)
		v2.ctl = true
		agent2.view(t, "tipsport-1", true, "normal", "view on")
		agent2.sendText(t, viewStateJSON("tipsport-1", "live"))
		v2.state(t, "tipsport-1", "live", "", "live")
		v2.ctlState(t, "first", false, false, true)
		v2.sendText(t, takeMsg("desktop"))
		if m := v2.ctlState(t, "refused", false, false, true); m["why"] != "other_hold" {
			t.Fatalf("refusal: %v", m)
		}
		if r.held(id2, "tipsport-1") {
			t.Fatal("the second agent's window is held")
		}
	})
}

// ── scheduler race ────────────────────────────────────────────────────────────

func TestRemoteControl_TakeBeforeAnswerSchedulerSkipsWindow(t *testing.T) {
	t.Run("only window held: the order cannot go", func(t *testing.T) {
		r := newRemoteRig(t)
		r.botOnline(r.code, 16, true, tipB(1), betB())
		agent := r.openAgent(r.code)
		v := r.openView("tipsport-1", "")
		v.ctl = true
		agent.view(t, "tipsport-1", true, "normal", "view on")
		agent.sendText(t, viewStateJSON("tipsport-1", "live"))
		v.state(t, "tipsport-1", "live", "", "live")
		v.ctlState(t, "first", false, false, true)
		v.sendText(t, takeMsg("desktop"))
		agent.control(t, "tipsport-1", true, "take sent, no answer yet")
		// The status still says idle: only remoteHeld keeps the scheduler off.
		if a := postOrderOK(t, r.srv, r.token, tipBetOrder("k")); a.State != orderWaiting {
			t.Fatalf("order while the window is being taken: %+v, want waiting", a)
		}
		if view := getView(t, r.srv, r.token); func() bool {
			for _, b := range view.Books {
				if b.Bookmaker == "tipsport" && b.Ready {
					return true
				}
			}
			return false
		}() {
			t.Fatal("a held window is Ready")
		}
	})
	t.Run("another idle window gets it", func(t *testing.T) {
		r := newRemoteRig(t)
		bot := r.botOnline(r.code, 16, true, tipB(1), tipB(2), betB())
		agent := r.openAgent(r.code)
		v := r.openView("tipsport-1", "")
		v.ctl = true
		agent.view(t, "tipsport-1", true, "normal", "view on")
		agent.sendText(t, viewStateJSON("tipsport-1", "live"))
		v.state(t, "tipsport-1", "live", "", "live")
		v.ctlState(t, "first", false, false, true)
		v.sendText(t, takeMsg("desktop"))
		agent.control(t, "tipsport-1", true, "take sent")
		postOrderOK(t, r.srv, r.token, tipBetOrder("k"))
		o := readOrderSkip(t, bot)
		if o.Legs[0].WindowID != "tipsport-2" {
			t.Fatalf("order went to %+v, want tipsport-2", o.Legs)
		}
	})
}

// ── grant, timeout, change of controller, back ────────────────────────────────

func TestRemoteControl_Grant(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	v2 := r.openView("tipsport-1", "")
	v2.ctl = true
	v2.state(t, "tipsport-1", "live", "", "late joiner")
	v2.ctlState(t, "late joiner's controlState", false, false, true)
	v.sendText(t, takeMsg("phone"))
	c := agent.control(t, "tipsport-1", true, "control on")
	if c["dev"] != "phone" {
		t.Fatalf("control: %v", c)
	}
	if !r.held(r.codeID, "tipsport-1") {
		t.Fatal("remoteHeld is not set at the take")
	}
	if p := v.ctlState(t, "requester", false, false, true); p["pending"] != true {
		t.Fatalf("requester: %v", p)
	}
	if p := v2.ctlState(t, "other viewer", false, false, true); p["pending"] != nil {
		t.Fatalf("other viewer must not see pending: %v", p)
	}
	agent.sendText(t, answerOn(c["sid"].(string)))
	if g := v.ctlState(t, "controller", true, true, true); g["dev"] != "phone" {
		t.Fatalf("controller: %v", g)
	}
	v2.ctlState(t, "other viewer after grant", true, false, true)
}

func TestRemoteControl_GrantTimeout(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	v.sendText(t, takeMsg("desktop"))
	c := agent.control(t, "tipsport-1", true, "control on")
	sid := c["sid"].(string)
	v.ctlState(t, "pending", false, false, true)
	r.clk.advance(9 * time.Second)
	r.bots.remote.sweep()
	agent.nothing(t, 100*time.Millisecond, "9 s: still waiting")
	r.clk.advance(time.Second)
	r.bots.remote.sweep()
	if got := v.ctlState(t, "timeout", false, false, true); got["why"] != "timeout" {
		t.Fatalf("timeout: %v", got)
	}
	off := agent.control(t, "tipsport-1", false, "off after timeout")
	if off["sid"] != sid || off["why"] != "timeout" {
		t.Fatalf("control off: %v", off)
	}
	r.waitHeld(r.codeID, "tipsport-1", false)
	agent.sendText(t, answerOn(sid)) // a late grant with the old sid
	v.nothing(t, 150*time.Millisecond, "a late on:true is ignored")
	if r.holdCount() != 0 || r.held(r.codeID, "tipsport-1") {
		t.Fatal("a late answer made a record")
	}
}

func TestRemoteControl_ChangeOfController(t *testing.T) {
	r := newRemoteRig(t)
	agent, v1 := r.ctlSetup()
	sid1 := r.grant(agent, v1)
	v2 := r.openView("tipsport-1", "")
	v2.ctl = true
	v2.state(t, "tipsport-1", "live", "", "second viewer")
	v2.ctlState(t, "second viewer's state", true, false, true)
	v2.sendText(t, takeMsg("phone"))
	c := agent.control(t, "tipsport-1", true, "change of controller")
	sid2 := c["sid"].(string)
	if sid2 == sid1 || c["dev"] != "phone" {
		t.Fatalf("control: %v (old sid %s)", c, sid1)
	}
	if got := v1.ctlState(t, "old controller", true, false, true); got["dev"] != "phone" {
		t.Fatalf("old controller: %v", got)
	}
	v2.ctlState(t, "new controller", true, true, true)
	agent.sendText(t, answerOn(sid2))
	v1.nothing(t, 150*time.Millisecond, "answer changes nothing the old controller was not told")
	v2.nothing(t, 150*time.Millisecond, "answer changes nothing the new controller was not told")
	// The old controller's input is dropped, the new one's goes out with the new sid.
	v1.sendText(t, validInput(1))
	agent.nothing(t, 200*time.Millisecond, "the old controller's input")
	v2.sendText(t, validInput(1))
	in := agent.text(t, "the new controller's input")
	if in["type"] != "input" || in["sid"] != sid2 {
		t.Fatalf("input: %v", in)
	}
	// An old-sid answer arriving late changes nothing.
	agent.sendText(t, answerOn(sid1))
	v2.nothing(t, 150*time.Millisecond, "old sid ignored")
}

func TestRemoteControl_BackFromAnyViewer(t *testing.T) {
	r := newRemoteRig(t)
	agent, v1 := r.ctlSetup()
	sid := r.grant(agent, v1)
	v2 := r.openView("tipsport-1", "")
	v2.ctl = true
	v2.state(t, "tipsport-1", "live", "", "second viewer")
	v2.ctlState(t, "second viewer's state", true, false, true)
	v2.sendText(t, `{"type":"control","on":false}`)
	off := agent.control(t, "tipsport-1", false, "back is forwarded")
	if off["sid"] != sid || off["why"] != "back" {
		t.Fatalf("control off: %v", off)
	}
	if !r.held(r.codeID, "tipsport-1") {
		t.Fatal("the record stays until the agent answers")
	}
	agent.sendText(t, answerOff(sid, "back"))
	if got := v1.ctlState(t, "controller", false, false, true); got["why"] != "back" {
		t.Fatalf("controller: %v", got)
	}
	if got := v2.ctlState(t, "other viewer", false, false, true); got["why"] != nil {
		t.Fatalf("other viewer gets no why: %v", got)
	}
	r.waitHeld(r.codeID, "tipsport-1", false)
}

func TestRemoteControl_BackUnanswered(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	r.grant(agent, v)
	v.sendText(t, `{"type":"control","on":false}`)
	agent.control(t, "tipsport-1", false, "back")
	r.clk.advance(10 * time.Second)
	r.bots.remote.sweep()
	v.ctlState(t, "gone anyway", false, false, true)
	r.waitHeld(r.codeID, "tipsport-1", false)
}

func TestRemoteControl_AgentEndsHold(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	sid := r.grant(agent, v)
	agent.sendText(t, answerOff(sid, "idle"))
	if got := v.ctlState(t, "ended", false, false, true); got["why"] != "idle" {
		t.Fatalf("ended: %v", got)
	}
	r.waitHeld(r.codeID, "tipsport-1", false)
	agent.sendText(t, `{"type":"controlState","window_id":"tipsport-1","sid":"`+sid+`","on":false,"why":"nonsense"}`)
	v.nothing(t, 100*time.Millisecond, "an unknown why is dropped")
}

func TestRemoteControl_ControlRateTwoPerSecond(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	v.sendText(t, takeMsg("desktop"))
	agent.control(t, "tipsport-1", true, "first")
	v.ctlState(t, "pending", false, false, true)
	v.sendText(t, takeMsg("desktop"))
	agent.control(t, "tipsport-1", true, "second")
	v.sendText(t, takeMsg("desktop"))
	v.sendText(t, takeMsg("desktop"))
	agent.nothing(t, 200*time.Millisecond, "the third and fourth are dropped")
}

// ── viewers gone ──────────────────────────────────────────────────────────────

func TestRemoteControl_ViewersGone(t *testing.T) {
	t.Run("ends at 120 s, not 119 s", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		sid := r.grant(agent, v)
		v.c.Close(websocket.StatusNormalClosure, "")
		r.waitViewers(0)
		agent.view(t, "tipsport-1", false, "", "view off")
		r.clk.advance(119 * time.Second)
		r.bots.remote.sweep()
		agent.nothing(t, 150*time.Millisecond, "119 s")
		r.clk.advance(time.Second)
		r.bots.remote.sweep()
		off := agent.control(t, "tipsport-1", false, "viewers gone")
		if off["sid"] != sid || off["why"] != "viewers_gone" {
			t.Fatalf("control off: %v", off)
		}
		agent.sendText(t, answerOff(sid, "viewers_gone"))
		r.waitHeld(r.codeID, "tipsport-1", false)
	})
	t.Run("a viewer back at 60 s cancels it", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		r.grant(agent, v)
		v.c.Close(websocket.StatusNormalClosure, "")
		r.waitViewers(0)
		agent.view(t, "tipsport-1", false, "", "view off")
		r.clk.advance(60 * time.Second)
		r.bots.remote.sweep()
		v2 := r.openView("tipsport-1", "")
		v2.ctl = true
		agent.view(t, "tipsport-1", true, "normal", "view on again")
		r.waitViewers(1)
		r.clk.advance(200 * time.Second)
		r.bots.remote.sweep()
		agent.nothing(t, 150*time.Millisecond, "no control off")
		if !r.held(r.codeID, "tipsport-1") {
			t.Fatal("the hold was dropped")
		}
	})
	t.Run("the controller leaves, another viewer stays", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v1 := r.ctlSetup()
		sid := r.grant(agent, v1)
		v2 := r.openView("tipsport-1", "")
		v2.ctl = true
		v2.state(t, "tipsport-1", "live", "", "second")
		v2.ctlState(t, "second", true, false, true)
		v1.c.Close(websocket.StatusNormalClosure, "")
		r.waitViewers(1)
		r.clk.advance(300 * time.Second)
		r.bots.remote.sweep()
		agent.nothing(t, 150*time.Millisecond, "the hold goes on without a controller")
		v2.sendText(t, validInput(1))
		agent.nothing(t, 150*time.Millisecond, "no input without a controller")
		_ = sid
	})
}

// ── agent socket drop and adoption ────────────────────────────────────────────

func TestRemoteControl_AgentSocketDropAndAdoption(t *testing.T) {
	t.Run("reconnect adopts the same sid", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		sid := r.grant(agent, v)
		agent.c.Close(websocket.StatusNormalClosure, "")
		r.waitAgent(r.code, false)
		v.state(t, "tipsport-1", "agent_offline", "", "agent gone")
		v.ctlState(t, "kept, can false", true, true, false)
		if !r.held(r.codeID, "tipsport-1") {
			t.Fatal("remoteHeld dropped with the socket")
		}
		agent2 := r.openAgent(r.code)
		agent2.view(t, "tipsport-1", true, "normal", "view on")
		agent2.sendText(t, answerOn(sid))
		v.ctlState(t, "restored", true, true, true)
		v.sendText(t, validInput(1))
		if in := agent2.text(t, "input after adoption"); in["type"] != "input" || in["sid"] != sid {
			t.Fatalf("input: %v", in)
		}
	})
	t.Run("no reconnect in 120 s", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		r.grant(agent, v)
		agent.c.Close(websocket.StatusNormalClosure, "")
		r.waitAgent(r.code, false)
		v.state(t, "tipsport-1", "agent_offline", "", "agent gone")
		v.ctlState(t, "kept", true, true, false)
		r.clk.advance(119 * time.Second)
		r.bots.remote.sweep()
		if r.holdCount() != 1 {
			t.Fatal("record dropped early")
		}
		r.clk.advance(time.Second)
		r.bots.remote.sweep()
		v.ctlState(t, "deleted", false, false, false)
		r.waitHeld(r.codeID, "tipsport-1", false)
	})
	t.Run("a gateway restart: adoption creates the record", func(t *testing.T) {
		r := newRemoteRig(t)
		r.botOnline(r.code, 16, true, tip1)
		agent := r.openAgent(r.code)
		v := r.openView("tipsport-1", "")
		v.ctl = true
		agent.view(t, "tipsport-1", true, "normal", "view on")
		agent.sendText(t, answerOn("00112233445566ff"))
		agent.sendText(t, viewStateJSON("tipsport-1", "live"))
		v.state(t, "tipsport-1", "live", "", "live")
		v.ctlState(t, "adopted, after the first viewState", true, false, true)
		v.nothing(t, 150*time.Millisecond, "no second controlState")
		if !r.held(r.codeID, "tipsport-1") {
			t.Fatal("adoption did not set remoteHeld")
		}
		// Back works on an adopted record.
		v.sendText(t, `{"type":"control","on":false}`)
		off := agent.control(t, "tipsport-1", false, "back")
		if off["sid"] != "00112233445566ff" {
			t.Fatalf("control off: %v", off)
		}
	})
	t.Run("another sid than the record's: the agent is told to let go", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		r.grant(agent, v)
		agent.c.Close(websocket.StatusNormalClosure, "")
		r.waitAgent(r.code, false)
		v.state(t, "tipsport-1", "agent_offline", "", "gone")
		v.ctlState(t, "kept", true, true, false)
		agent2 := r.openAgent(r.code)
		agent2.view(t, "tipsport-1", true, "normal", "view on")
		agent2.sendText(t, answerOn("aaaaaaaaaaaaaaaa"))
		off := agent2.control(t, "tipsport-1", false, "off for the stranger")
		if off["sid"] != "aaaaaaaaaaaaaaaa" || off["why"] != "back" {
			t.Fatalf("control off: %v", off)
		}
	})
}

// ── input ─────────────────────────────────────────────────────────────────────

func TestRemoteControl_InputReMarshalled(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	sid := r.grant(agent, v)
	v.sendText(t, `{"type":"input","seq":1,"ts":1500,"__proto__":{"x":1},"evil":true,"events":[`+
		`{"k":"move","x":0.5,"y":0.25,"f":3,"t":0,"evil":"x","__proto__":{"a":1}},`+
		`{"k":"down","x":0.5,"y":0.25,"f":3,"t":10,"b":0,"mods":0},`+
		`{"k":"wheel","x":0.5,"y":0.25,"f":3,"t":20,"n":-3,"mods":8},`+
		`{"k":"keydown","t":30,"key":"a","code":"KeyA","mods":2},`+
		`{"k":"text","t":40,"text":"ahoj ě@"}]}`)
	got := agent.text(t, "input")
	if _, ok := got["evil"]; ok {
		t.Fatalf("extra field passed: %v", got)
	}
	if _, ok := got["__proto__"]; ok {
		t.Fatalf("extra field passed: %v", got)
	}
	if got["type"] != "input" || got["window_id"] != "tipsport-1" || got["sid"] != sid || got["seq"] != 1.0 || got["ts"] != 1500.0 {
		t.Fatalf("input: %v", got)
	}
	evs := got["events"].([]any)
	if len(evs) != 5 {
		t.Fatalf("events: %v", evs)
	}
	for _, e := range evs {
		for k := range e.(map[string]any) {
			if k == "evil" || k == "__proto__" {
				t.Fatalf("extra field in an event: %v", e)
			}
		}
	}
	if m := evs[2].(map[string]any); m["n"] != -3.0 || m["mods"] != 8.0 {
		t.Fatalf("wheel: %v", m)
	}
	if m := evs[4].(map[string]any); m["text"] != "ahoj ě@" {
		t.Fatalf("text: %v", m)
	}
}

func TestRemoteControl_InputFloodAndSize(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	r.grant(agent, v)
	// 8193 bytes: dropped by the size check, the socket stays (the read limit is 16 384).
	v.sendText(t, `{"type":"input","seq":1,"ts":0,"events":[],"pad":"`+strings.Repeat("x", 8193)+`"}`)
	v.sendText(t, validInput(1))
	if in := agent.text(t, "a valid one still passes"); in["type"] != "input" {
		t.Fatalf("%v", in)
	}
	for i := 0; i < 101; i++ {
		ctxErr := v.c.Write(context.Background(), websocket.MessageText, []byte(`{"type":"input"}`))
		if ctxErr != nil {
			break
		}
	}
	v.closedWith(t, websocket.StatusPolicyViolation, "more than 100 input messages in a second")
}

// hubRig is the hub alone with a fake agent (nothing drains its queue) and one controlling viewer.
func hubRig() (*remoteHub, *remoteViewer, *remoteAgent) {
	r := newRemoteHub()
	a := &remoteAgent{out: make(chan []byte, remoteQueueMax), userID: 1, codeID: 1}
	r.agents[1], r.protos[1] = a, remoteControlProto
	key := streamKey{1, "tipsport-1"}
	v := &remoteViewer{userID: 1, key: key, wake: make(chan struct{}, 1)}
	r.streams[key] = &remoteStream{key: key, viewers: []*remoteViewer{v}, sharps: map[string]*remoteSharp{}, liveState: true}
	r.holds[key] = &remoteHold{userID: 1, sid: "0123456789abcdef", on: true, controller: v, dev: "desktop"}
	return r, v, a
}

func inputOf(seq int, events string) []byte {
	return []byte(fmt.Sprintf(`{"type":"input","seq":%d,"ts":10,"events":[%s]}`, seq, events))
}

func TestRemoteControl_InputValidation(t *testing.T) {
	mv := `{"k":"move","x":0.5,"y":0.5,"f":1,"t":0}`
	bad := map[string]string{
		"bad kind":               `{"k":"drag","x":0.5,"y":0.5,"f":1,"t":0}`,
		"x above 1":              `{"k":"move","x":1.01,"y":0.5,"f":1,"t":0}`,
		"y below 0":              `{"k":"move","x":0.5,"y":-0.1,"f":1,"t":0}`,
		"f zero":                 `{"k":"move","x":0.5,"y":0.5,"f":0,"t":0}`,
		"f fraction":             `{"k":"move","x":0.5,"y":0.5,"f":1.5,"t":0}`,
		"no t":                   `{"k":"move","x":0.5,"y":0.5,"f":1}`,
		"t above 1000":           `{"k":"move","x":0.5,"y":0.5,"f":1,"t":1001}`,
		"b is 2":                 `{"k":"down","x":0.5,"y":0.5,"f":1,"t":0,"b":2,"mods":0}`,
		"down without b":         `{"k":"down","x":0.5,"y":0.5,"f":1,"t":0,"mods":0}`,
		"mods 16":                `{"k":"up","x":0.5,"y":0.5,"f":1,"t":0,"b":0,"mods":16}`,
		"move with a button":     `{"k":"move","x":0.5,"y":0.5,"f":1,"t":0,"b":0}`,
		"move with a key":        `{"k":"move","x":0.5,"y":0.5,"f":1,"t":0,"key":"a"}`,
		"wheel n zero":           `{"k":"wheel","x":0.5,"y":0.5,"f":1,"t":0,"n":0}`,
		"wheel n 11":             `{"k":"wheel","x":0.5,"y":0.5,"f":1,"t":0,"n":11}`,
		"wheel n and dx":         `{"k":"wheel","x":0.5,"y":0.5,"f":1,"t":0,"n":1,"dx":0,"dy":0}`,
		"wheel dx only":          `{"k":"wheel","x":0.5,"y":0.5,"f":1,"t":0,"dx":0.1}`,
		"wheel dy 2.5":           `{"k":"wheel","x":0.5,"y":0.5,"f":1,"t":0,"dx":0,"dy":2.5}`,
		"key of 33 chars":        `{"k":"keydown","t":0,"key":"` + strings.Repeat("k", 33) + `","code":"","mods":0}`,
		"empty key":              `{"k":"keydown","t":0,"key":"","code":"","mods":0}`,
		"code with a symbol":     `{"k":"keyup","t":0,"key":"a","code":"Key-A","mods":0}`,
		"code of 25 chars":       `{"k":"keyup","t":0,"key":"a","code":"` + strings.Repeat("A", 25) + `","mods":0}`,
		"key with a pointer":     `{"k":"keydown","t":0,"key":"a","x":0.1,"mods":0}`,
		"text of 257 runes":      `{"k":"text","t":0,"text":"` + strings.Repeat("ě", 257) + `"}`,
		"empty text":             `{"k":"text","t":0,"text":""}`,
		"text with a newline":    `{"k":"text","t":0,"text":"a\nb"}`,
		"text with a bell":       `{"k":"text","t":0,"text":"a\u0007b"}`,
		"text with a C1 control": `{"k":"text","t":0,"text":"a\u0085b"}`,
		"text with mods":         `{"k":"text","t":0,"text":"a","mods":0}`,
	}
	for name, ev := range bad {
		t.Run(name, func(t *testing.T) {
			r, v, a := hubRig()
			if !r.remoteInput(v, inputOf(1, mv+","+ev)) {
				t.Fatal("closed")
			}
			if len(a.out) != 0 || r.inDrop[dropSchema].Load() != 1 {
				t.Fatalf("forwarded %d, schema drops %d: the whole message must go", len(a.out), r.inDrop[dropSchema].Load())
			}
		})
	}
	good := map[string]string{
		"256 runes of text": `{"k":"text","t":0,"text":"` + strings.Repeat("ě", 256) + `"}`,
		"wheel notches":     `{"k":"wheel","x":0.5,"y":0.5,"f":1,"t":0,"n":-10,"mods":8}`,
		"touchpad wheel":    `{"k":"wheel","x":0,"y":1,"f":9,"t":0,"dx":-2,"dy":0.5}`,
		"key without code":  `{"k":"keydown","t":0,"key":"Enter","mods":0}`,
		"32 char key":       `{"k":"keydown","t":0,"key":"` + strings.Repeat("k", 32) + `","code":"Digit2","mods":15}`,
		"up":                `{"k":"up","x":1,"y":1,"f":1,"t":1000,"b":0,"mods":0}`,
	}
	for name, ev := range good {
		t.Run(name, func(t *testing.T) {
			r, v, a := hubRig()
			r.remoteInput(v, inputOf(1, ev))
			if len(a.out) != 1 {
				t.Fatalf("not forwarded (schema drops %d)", r.inDrop[dropSchema].Load())
			}
		})
	}
	t.Run("t decreasing", func(t *testing.T) {
		r, v, a := hubRig()
		r.remoteInput(v, inputOf(1, `{"k":"move","x":0.5,"y":0.5,"f":1,"t":50},{"k":"move","x":0.5,"y":0.5,"f":1,"t":49}`))
		if len(a.out) != 0 {
			t.Fatal("forwarded")
		}
	})
	t.Run("65 events", func(t *testing.T) {
		r, v, a := hubRig()
		r.remoteInput(v, inputOf(1, strings.TrimSuffix(strings.Repeat(mv+",", 65), ",")))
		if len(a.out) != 0 {
			t.Fatal("forwarded")
		}
		r.remoteInput(v, inputOf(2, strings.TrimSuffix(strings.Repeat(mv+",", 64), ",")))
		if len(a.out) != 1 {
			t.Fatal("64 events must pass")
		}
	})
	t.Run("no events, bad seq, bad ts", func(t *testing.T) {
		r, v, a := hubRig()
		r.remoteInput(v, inputOf(1, ``))
		r.remoteInput(v, inputOf(0, mv))
		r.remoteInput(v, []byte(`{"type":"input","seq":1,"ts":-1,"events":[`+mv+`]}`))
		r.remoteInput(v, []byte(`{"type":"input","seq":1,"events":[`+mv+`]}`))
		if len(a.out) != 0 {
			t.Fatal("forwarded")
		}
	})
	t.Run("seq and ts only grow", func(t *testing.T) {
		r, v, a := hubRig()
		r.remoteInput(v, inputOf(5, mv))
		r.remoteInput(v, inputOf(5, mv))                                              // same seq
		r.remoteInput(v, inputOf(4, mv))                                              // older
		r.remoteInput(v, []byte(`{"type":"input","seq":6,"ts":9,"events":[`+mv+`]}`)) // ts below the last (10)
		if len(a.out) != 1 {
			t.Fatalf("%d forwarded, want 1", len(a.out))
		}
	})
	t.Run("8193 bytes", func(t *testing.T) {
		r, v, a := hubRig()
		r.remoteInput(v, []byte(`{"type":"input","seq":1,"ts":0,"events":[`+mv+`],"pad":"`+strings.Repeat("x", 8193)+`"}`))
		if len(a.out) != 0 || r.inDrop[dropSize].Load() != 1 {
			t.Fatalf("forwarded %d, size drops %d", len(a.out), r.inDrop[dropSize].Load())
		}
	})
}

func TestRemoteControl_InputRateAndQueue(t *testing.T) {
	mv := `{"k":"move","x":0.5,"y":0.5,"f":1,"t":0}`
	t.Run("51 in a second: 50 forwarded", func(t *testing.T) {
		r, v, a := hubRig()
		got := 0
		for i := 1; i <= 51; i++ {
			if !r.remoteInput(v, inputOf(i, mv)) {
				t.Fatal("closed")
			}
			for len(a.out) > 0 {
				<-a.out
				got++
			}
		}
		if got != 50 || r.inDrop[dropRate].Load() != 1 {
			t.Fatalf("%d forwarded, rate drops %d; want 50 and 1", got, r.inDrop[dropRate].Load())
		}
	})
	t.Run("101 in a second: flood", func(t *testing.T) {
		r, v, a := hubRig()
		for i := 1; i <= 100; i++ {
			if !r.remoteInput(v, inputOf(i, mv)) {
				t.Fatalf("closed at %d", i)
			}
			for len(a.out) > 0 {
				<-a.out
			}
		}
		if r.remoteInput(v, inputOf(101, mv)) {
			t.Fatal("the 101st must close the viewer")
		}
	})
	t.Run("not the controller", func(t *testing.T) {
		r, _, a := hubRig()
		other := &remoteViewer{userID: 1, key: streamKey{1, "tipsport-1"}, wake: make(chan struct{}, 1)}
		r.remoteInput(other, inputOf(1, mv))
		if len(a.out) != 0 || r.inDrop[dropNotController].Load() != 1 {
			t.Fatal("a non-controller's input went through")
		}
	})
	t.Run("a pending grant is not a controller", func(t *testing.T) {
		r, v, a := hubRig()
		r.holds[v.key].on = false
		r.remoteInput(v, inputOf(1, mv))
		if len(a.out) != 0 {
			t.Fatal("forwarded before the grant")
		}
	})
	t.Run("a full queue drops input but control off still goes", func(t *testing.T) {
		r, v, a := hubRig()
		for i := 1; i <= remoteInputFIFOCap; i++ {
			r.remoteInput(v, inputOf(i, mv))
		}
		if len(a.out) != remoteInputFIFOCap {
			t.Fatalf("%d queued", len(a.out))
		}
		r.remoteInput(v, inputOf(remoteInputFIFOCap+1, mv))
		if len(a.out) != remoteInputFIFOCap || r.inDrop[dropQueue].Load() != 1 {
			t.Fatalf("queued %d, queue drops %d", len(a.out), r.inDrop[dropQueue].Load())
		}
		r.back(v)
		if len(a.out) != remoteInputFIFOCap+1 {
			t.Fatal("control off was not queued")
		}
		for i := 0; i < remoteInputFIFOCap; i++ {
			<-a.out
		}
		var m map[string]any
		json.Unmarshal(<-a.out, &m)
		if m["type"] != "control" || m["on"] != false || m["why"] != "back" {
			t.Fatalf("last message: %v", m)
		}
	})
}

func TestRemoteControl_InputDropForwardedToController(t *testing.T) {
	r := newRemoteRig(t)
	agent, v1 := r.ctlSetup()
	sid := r.grant(agent, v1)
	v2 := r.openView("tipsport-1", "")
	v2.ctl = true
	v2.state(t, "tipsport-1", "live", "", "second")
	v2.ctlState(t, "second", true, false, true)
	agent.sendText(t, fmt.Sprintf(`{"type":"inputDrop","window_id":"tipsport-1","sid":%q,"why":"moved","n":2}`, sid))
	if m := v1.text(t, "inputDrop"); m["type"] != "inputDrop" || m["why"] != "moved" || m["n"] != 2.0 {
		t.Fatalf("inputDrop: %v", m)
	}
	v2.nothing(t, 150*time.Millisecond, "only the controller gets it")
	for _, bad := range []string{
		fmt.Sprintf(`{"type":"inputDrop","window_id":"tipsport-1","sid":%q,"why":"nope","n":2}`, sid),
		fmt.Sprintf(`{"type":"inputDrop","window_id":"tipsport-1","sid":%q,"why":"moved","n":0}`, sid),
		fmt.Sprintf(`{"type":"inputDrop","window_id":"tipsport-1","sid":%q,"why":"moved","n":10001}`, sid),
		`{"type":"inputDrop","window_id":"tipsport-1","sid":"bbbbbbbbbbbbbbbb","why":"moved","n":1}`,
	} {
		agent.sendText(t, bad)
	}
	v1.nothing(t, 150*time.Millisecond, "malformed or wrong-sid inputDrops are dropped")
}

// ── window state, alerts, isolation ───────────────────────────────────────────

func TestRemoteControl_WindowStateRemote(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 16, true, win("tipsport", 1, "remote"))
	if got := windowProblem(botWindow{State: "remote"}, false); got != "" {
		t.Fatalf("windowProblem(remote) = %q: no alert for a held window", got)
	}
	if _, ok := windowProblemTitles["remote"]; ok {
		t.Fatal("remote must have no alert title")
	}
	for _, b := range getView(t, r.srv, r.token).Books {
		if b.Bookmaker == "tipsport" && (b.Ready || b.Usable) {
			t.Fatalf("a remote window is Ready/Usable: %+v", b)
		}
	}
	if s, b := postOrder(t, r.srv, r.token, tipBetOrder("k")); s != 409 {
		t.Fatalf("order for a held book: %d %s", s, b)
	}
}

func TestRemoteControl_TwoUsersIsolated(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	r.grant(agent, v)
	token2 := newUser(t, r.svc, "u2@example.com", "user")
	code2, id2 := newBotCode(t, r.srv, token2, "Other PC")
	r.botOnline(code2, 16, true, tip1)
	agent2 := r.openAgent(code2)
	// User 2 cannot watch user 1's agent.
	if _, status, err := dial(t, r.srv, viewPath(r.codeID, "tipsport-1", ""), r.viewHeader(token2)); err == nil || status != 404 {
		t.Fatalf("user 2 on user 1's agent: %d %v", status, err)
	}
	conn, status, err := dial(t, r.srv, viewPath(id2, "tipsport-1", ""), r.viewHeader(token2))
	if err != nil {
		t.Fatalf("view: %d %v", status, err)
	}
	v2 := newTConn(t, conn)
	v2.ctl = true
	agent2.view(t, "tipsport-1", true, "normal", "view on")
	agent2.sendText(t, viewStateJSON("tipsport-1", "live"))
	v2.state(t, "tipsport-1", "live", "", "live")
	v2.ctlState(t, "first", false, false, true)
	v2.sendText(t, takeMsg("desktop")) // user 1 holds the same window id: not an other_hold for user 2
	c := agent2.control(t, "tipsport-1", true, "user 2's take")
	v2.ctlState(t, "pending", false, false, true)
	agent2.sendText(t, answerOn(c["sid"].(string)))
	v2.ctlState(t, "granted", true, true, true)
	v.nothing(t, 150*time.Millisecond, "user 1 hears nothing of user 2's hold")
	if !r.held(r.codeID, "tipsport-1") || !r.held(id2, "tipsport-1") {
		t.Fatal("each agent's window is held on its own")
	}
	// Back on user 2's side leaves user 1's hold alone.
	v2.sendText(t, `{"type":"control","on":false}`)
	off := agent2.control(t, "tipsport-1", false, "back")
	agent2.sendText(t, answerOff(off["sid"].(string), "back"))
	v2.ctlState(t, "ended", false, false, true)
	r.waitHeld(id2, "tipsport-1", false)
	if !r.held(r.codeID, "tipsport-1") {
		t.Fatal("user 1's hold was cleared")
	}
}

// ── G7: frames to a backed-up viewer at 25 fps ────────────────────────────────

func TestRemoteControl_FramesNewestWinsAt25fps(t *testing.T) {
	r := newRemoteRig(t)
	r.botOnline(r.code, 16, true, tip1)
	agent := r.openAgent(r.code)
	conn, status, err := dial(t, r.srv, viewPath(r.codeID, "tipsport-1", ""), r.viewHeader(r.token))
	if err != nil {
		t.Fatalf("stalled viewer: %d %v", status, err)
	}
	conn.SetReadLimit(4 << 20)
	t.Cleanup(func() { conn.CloseNow() })
	agent.view(t, "tipsport-1", true, "normal", "view on")
	r.waitViewers(1)
	reader := r.openView("tipsport-1", "")
	r.waitViewers(2)
	before := r.bots.remote.dropped.Load()
	const n, size = 150, 120_000
	for i := 1; i <= n; i++ { // 25 fps for 6 s
		agent.send(t, websocket.MessageBinary, remoteMsg(remoteKindFrame, frameHdr("tipsport-1", i), size))
		time.Sleep(40 * time.Millisecond)
	}
	for {
		m := reader.next(t, "reader's frames")
		if m.typ != websocket.MessageBinary {
			continue
		}
		if _, h, _ := parseRemoteFrame(m.data); h.Seq == n {
			break
		}
	}
	if r.bots.remote.dropped.Load() == before {
		t.Fatal("no frame was counted as replaced for the stalled viewer")
	}
	// It reads now: whatever it gets is in order, ends with the newest frame, and is far fewer than n.
	last, got := int64(0), 0
	for {
		ctx, cancel := contextTimeout(5 * time.Second)
		_, data, err := conn.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("stalled viewer: %v", err)
		}
		_, h, perr := parseRemoteFrame(data)
		if perr != nil {
			continue
		}
		if h.Seq <= last {
			t.Fatalf("an older frame %d came after %d", h.Seq, last)
		}
		last, got = h.Seq, got+1
		if h.Seq == n {
			break
		}
	}
	if got >= n {
		t.Fatalf("the stalled viewer got %d of %d frames: nothing was dropped", got, n)
	}
}

func contextTimeout(d time.Duration) (ctx context.Context, cancel context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

// ── review fixes ──────────────────────────────────────────────────────────────

func TestRemoteControl_ChangeOfControllerBackstop(t *testing.T) {
	t.Run("the agent lets go of the old sid before answering the new one", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v1 := r.ctlSetup()
		sid1 := r.grant(agent, v1)
		v2 := r.openView("tipsport-1", "")
		v2.ctl = true
		v2.state(t, "tipsport-1", "live", "", "second viewer")
		v2.ctlState(t, "second viewer's state", true, false, true)
		v2.sendText(t, takeMsg("phone"))
		sid2 := agent.control(t, "tipsport-1", true, "change")["sid"].(string)
		v1.ctlState(t, "old controller", true, false, true)
		v2.ctlState(t, "new controller", true, true, true)
		agent.sendText(t, answerOff(sid1, "idle"))
		v1.ctlState(t, "back to pending", false, false, true)
		v2.ctlState(t, "pending for the requester", false, false, true)
		r.clk.advance(10 * time.Second)
		r.bots.remote.sweep()
		if got := v2.ctlState(t, "timeout", false, false, true); got["why"] != "timeout" {
			t.Fatalf("timeout: %v", got)
		}
		if off := agent.control(t, "tipsport-1", false, "off after timeout"); off["sid"] != sid2 {
			t.Fatalf("control off: %v", off)
		}
		r.waitHeld(r.codeID, "tipsport-1", false)
	})
	t.Run("the agent never answers the new sid: the 10 s timeout applies although the window is on", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v1 := r.ctlSetup()
		r.grant(agent, v1)
		v2 := r.openView("tipsport-1", "")
		v2.ctl = true
		v2.state(t, "tipsport-1", "live", "", "second viewer")
		v2.ctlState(t, "second viewer's state", true, false, true)
		v2.sendText(t, takeMsg("phone"))
		agent.control(t, "tipsport-1", true, "change")
		r.clk.advance(9 * time.Second)
		r.bots.remote.sweep()
		if r.holdCount() != 1 {
			t.Fatal("ended early")
		}
		r.clk.advance(time.Second)
		r.bots.remote.sweep()
		r.waitHeld(r.codeID, "tipsport-1", false)
		agent.control(t, "tipsport-1", false, "off after timeout")
	})
}

func TestRemoteControl_ControlStateWaitsForViewStateAndDedups(t *testing.T) {
	r, v, _ := hubRig()
	key := v.key
	r.mu.Lock()
	r.ctlAllLocked(key, nil, "")
	if len(v.fifo) != 0 {
		t.Fatalf("a controlState before the first viewState: %d queued", len(v.fifo))
	}
	v.pushStateLocked([]byte(`{"type":"viewState"}`))
	if len(v.fifo) != 2 || !strings.Contains(string(v.fifo[1]), "controlState") {
		t.Fatalf("state then the held controlState: %q", v.fifo)
	}
	r.ctlAllLocked(key, nil, "")
	r.ctlAllLocked(key, nil, "")
	if len(v.fifo) != 2 {
		t.Fatalf("a repeated controlState was sent: %d", len(v.fifo))
	}
	r.ctlAllLocked(key, v, "idle")
	if len(v.fifo) != 3 {
		t.Fatalf("an end with a why must go out: %d", len(v.fifo))
	}
	if m := r.ctlRefusalLocked(v, "order"); !strings.Contains(string(m), `"on":false`) || !strings.Contains(string(m), `"mine":false`) {
		t.Fatalf("a refusal carries on:false: %s", m)
	}
	r.mu.Unlock()
}

func TestRemoteControl_SlidingRateWindow(t *testing.T) {
	var w rateWin
	t0 := time.Now()
	n := 0
	for i := 0; i < 100; i++ { // 100 in the last 100 ms of a bucket
		n = w.add(t0.Add(900*time.Millisecond + time.Duration(i)*time.Millisecond))
	}
	if n != 100 {
		t.Fatalf("estimate %d, want 100", n)
	}
	for i := 0; i < 100; i++ { // 100 more right after the boundary: 200 within 200 ms
		n = w.add(t0.Add(time.Second + time.Duration(i)*time.Millisecond))
	}
	if n <= remoteInputFlood {
		t.Fatalf("a burst straddling the boundary estimated %d, want over %d", n, remoteInputFlood)
	}
	var s rateWin
	for i := 0; i < 90; i++ { // a steady 45 per second stays under the limit
		if n = s.add(t0.Add(time.Duration(i) * 22 * time.Millisecond)); n > remoteInputRate {
			t.Fatalf("steady 45/s estimated %d at %d", n, i)
		}
	}
}

func TestRemoteControl_AdoptionAndEndWithoutBotPresence(t *testing.T) {
	newHub := func(known, status bool) (*remoteHub, *remoteAgent) {
		r := newRemoteHub()
		r.knownWindow = func(int64, string) (bool, bool) { return known, status }
		a := &remoteAgent{out: make(chan []byte, remoteQueueMax), userID: 1, codeID: 1, opened: r.now()}
		r.agents[1], r.protos[1] = a, remoteControlProto
		return r, a
	}
	const sid = "0123456789abcdef"
	t.Run("an end of an existing record needs no window check", func(t *testing.T) {
		r, a := newHub(false, false)
		key := streamKey{1, "tipsport-1"}
		r.holds[key] = &remoteHold{userID: 1, sid: sid, on: true, acked: true}
		r.onControlState(a, remoteAgentText{WindowID: "tipsport-1", Sid: sid, On: ptr(false), Why: ptr("idle")})
		if r.holdCount() != 0 {
			t.Fatal("the end was dropped")
		}
	})
	t.Run("adoption before the first status", func(t *testing.T) {
		r, a := newHub(false, false)
		r.onControlState(a, remoteAgentText{WindowID: "tipsport-1", Sid: sid, On: ptr(true)})
		if r.holdCount() != 1 {
			t.Fatal("adoption refused although no status was seen")
		}
	})
	t.Run("adoption of a window the status lacks", func(t *testing.T) {
		r, a := newHub(false, true)
		r.onControlState(a, remoteAgentText{WindowID: "tipsport-1", Sid: sid, On: ptr(true)})
		if r.holdCount() != 0 {
			t.Fatal("adopted a window the agent does not have")
		}
	})
	t.Run("adoption below protocol 16", func(t *testing.T) {
		r, a := newHub(true, true)
		r.protos[1] = 15
		r.onControlState(a, remoteAgentText{WindowID: "tipsport-1", Sid: sid, On: ptr(true)})
		if r.holdCount() != 0 {
			t.Fatal("adopted below protocol 16")
		}
	})
	t.Run("the window opens again 5 s after the first status", func(t *testing.T) {
		r, a := newHub(true, true)
		clk := time.Now()
		r.now = func() time.Time { return clk }
		a.opened = clk
		clk = clk.Add(30 * time.Second)
		r.presenceChanged(1, remotePresence{online: true, proto: 16})
		r.onControlState(a, remoteAgentText{WindowID: "tipsport-1", Sid: sid, On: ptr(true)})
		if r.holdCount() != 1 {
			t.Fatal("adoption right after the first status refused")
		}
	})
}

func ptr[T any](v T) *T { return &v }

func TestRemoteControl_BackNotUndoneBySocketDrop(t *testing.T) {
	t.Run("Back on a detached record: the same sid re-adopted is told to let go", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		sid := r.grant(agent, v)
		agent.c.Close(websocket.StatusNormalClosure, "")
		r.waitAgent(r.code, false)
		v.state(t, "tipsport-1", "agent_offline", "", "agent gone")
		v.ctlState(t, "kept", true, true, false)
		v.sendText(t, `{"type":"control","on":false}`)
		if got := v.ctlState(t, "ended locally", false, false, false); got["why"] != "back" {
			t.Fatalf("ended: %v", got)
		}
		agent2 := r.openAgent(r.code)
		agent2.view(t, "tipsport-1", true, "normal", "view on")
		agent2.sendText(t, answerOn(sid))
		off := agent2.control(t, "tipsport-1", false, "off for the tombstone")
		if off["sid"] != sid || off["why"] != "back" {
			t.Fatalf("control off: %v", off)
		}
		if r.holdCount() != 0 {
			t.Fatal("the record came back")
		}
	})
	t.Run("Back sent, socket dropped before delivery: the adoption does not clear it", func(t *testing.T) {
		r := newRemoteRig(t)
		agent, v := r.ctlSetup()
		sid := r.grant(agent, v)
		v.sendText(t, `{"type":"control","on":false}`)
		agent.control(t, "tipsport-1", false, "back sent")
		agent.c.Close(websocket.StatusNormalClosure, "")
		r.waitAgent(r.code, false)
		agent2 := r.openAgent(r.code)
		agent2.view(t, "tipsport-1", true, "normal", "view on")
		agent2.sendText(t, answerOn(sid))
		off := agent2.control(t, "tipsport-1", false, "off again")
		if off["sid"] != sid || off["why"] != "back" {
			t.Fatalf("control off: %v", off)
		}
		agent2.sendText(t, answerOff(sid, "back"))
		r.waitHeld(r.codeID, "tipsport-1", false)
	})
}

func TestRemoteControl_PartlyDecodedViewMessageIgnored(t *testing.T) {
	r := newRemoteRig(t)
	agent, v := r.ctlSetup()
	// "q" is not a string: Unmarshal fails after filling type, on and dev.
	v.sendText(t, `{"type":"control","on":true,"dev":"desktop","q":5}`)
	agent.nothing(t, 200*time.Millisecond, "a message that failed to decode is not acted on")
	if r.holdCount() != 0 {
		t.Fatal("a hold was taken")
	}
}
