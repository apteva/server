package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// stoppedDelivery refuses agents that do not run, like the live transport.
type stoppedDelivery struct{ h *handoffTest }

func (w stoppedDelivery) Deliver(ctx context.Context, a *Agent, id, thread, message string) (*sdk.AgentEventReceipt, error) {
	if w.h.stopped[a.ID] {
		return nil, errors.New("agent is not running")
	}
	return w.h.wire.Deliver(ctx, a, id, thread, message)
}

func newDeliveryTest(t *testing.T) *handoffTest {
	h := newHandoffTest(t)
	h.s.interactionDelivery = stoppedDelivery{h}
	return h
}

func (h *handoffTest) deliver(now time.Time) {
	h.Helper()
	if e := h.s.followDeliveries(h.Context(), h.scope, now); e != nil {
		h.Fatal(e)
	}
}

func (h *handoffTest) row(id string) interactionRow {
	h.Helper()
	x, e := h.s.store.interaction(h.pid, id)
	if e != nil {
		h.Fatal(e)
	}
	return x
}

func (h *handoffTest) heard(id string) (n int) {
	for _, call := range h.wire.calls {
		if strings.Contains(call, id+":[system interaction]") {
			n++
		}
	}
	return n
}

func TestMessagesWaitForStoppedAgents(t *testing.T) {
	t.Run("an answer reaches a requester that was stopped", func(t *testing.T) {
		h := newDeliveryTest(t)
		_, work := h.delegate("work")
		h.stopped[h.manager.ID] = true
		in := spec.Input{Action: "reply", Parent: work.ID, Key: "r", Message: "42"}
		reply := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, in)
		if reply.Status != "delivering" || reply.Problem != waitsForAgent {
			t.Fatal(reply)
		}
		if w := h.work(work.ID); w.Status != spec.WorkDone || w.Result != "42" {
			t.Fatal(w)
		}
		// The same answer again is no second answer.
		if again := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, in); again.ID != reply.ID {
			t.Fatal(again)
		}
		h.deliver(time.Now())
		if h.heard(reply.ID) != 0 {
			t.Fatal("sent to a stopped agent")
		}
		h.stopped[h.manager.ID] = false
		h.deliver(time.Now())
		h.deliver(time.Now())
		if x := h.row(reply.ID); x.Status != "delivered" || x.Problem != "" || h.heard(reply.ID) != 1 {
			t.Fatal(x, h.wire.calls)
		}
	})
	t.Run("work waits, in order, for its agent", func(t *testing.T) {
		h := newDeliveryTest(t)
		h.stopped[h.files.ID] = true
		_, one := h.delegate("one")
		_, two := h.delegate("two")
		if w := h.work(one.ID); one.Status != "delivering" || w.Status != spec.WorkOpen || w.Problem != waitsForAgent {
			t.Fatal(one, w)
		}
		h.age(time.Hour)
		h.check()
		h.want(0, 0, one, "delivering") // Nobody is reminded of work it never got.
		h.stopped[h.files.ID] = false
		h.deliver(time.Now())
		h.want(0, 0, one, "pending")
		calls := strings.Join(h.wire.calls, "\n")
		if a, b := strings.Index(calls, one.ID+":["), strings.Index(calls, two.ID+":["); a < 0 || b < a {
			t.Fatal(calls)
		}
		oneInteraction(t, h.s, h.pid, interactionActor{agent: h.files}, spec.Input{Action: "reply", Parent: one.ID, Key: "r", Message: "42"})
		if w := h.work(one.ID); w.Status != spec.WorkDone {
			t.Fatal(w)
		}
	})
	t.Run("an operator message waits", func(t *testing.T) {
		h := newDeliveryTest(t)
		h.stopped[h.manager.ID] = true
		x := oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "manager", Key: "hi", Message: "Hello"})
		h.stopped[h.manager.ID] = false
		h.deliver(time.Now())
		h.want(0, 0, x, "pending")
	})
	t.Run("cancelled work never arrives", func(t *testing.T) {
		h := newDeliveryTest(t)
		h.stopped[h.files.ID] = true
		_, work := h.delegate("work")
		h.update(interactionActor{agent: h.manager}, spec.WorkUpdate{ID: work.ID, Action: "cancel", Reason: "Not needed"}, spec.WorkCancelled)
		h.stopped[h.files.ID] = false
		h.deliver(time.Now())
		h.want(0, 0, work, spec.StatusCancelled)
		if h.heard(work.ID) != 0 {
			t.Fatal(h.wire.calls)
		}
	})
	t.Run("a lost receipt is sent again", func(t *testing.T) {
		h := newDeliveryTest(t)
		h.wire.fail = true
		ask := oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "manager", Key: "ask", Message: "Total?"})
		if ask.Status != "unknown" {
			t.Fatal(ask)
		}
		h.wire.fail = false
		h.deliver(time.Now())
		h.want(0, 0, ask, "unknown") // The first attempt may still arrive.
		h.age(2 * time.Minute)
		h.deliver(time.Now())
		h.want(0, 0, ask, "pending")
		if a, b := h.wire.calls[0], h.wire.calls[1]; a != b {
			t.Fatal("Core refuses the same event with other content", a, b)
		}
	})
	t.Run("a Server restart loses nothing", func(t *testing.T) {
		h := newDeliveryTest(t)
		_, work := h.delegate("work")
		h.exec("UPDATE system_interactions SET status='delivering',execution_id='' WHERE id=?", work.ID)
		h.age(2 * time.Minute)
		h.deliver(time.Now())
		h.want(0, 0, work, "pending")
	})
	t.Run("rules that changed meanwhile count", func(t *testing.T) {
		h := newDeliveryTest(t)
		h.stopped[h.files.ID] = true
		_, work := h.delegate("work")
		st, e := h.s.store.routingState(h.pid)
		if e != nil {
			t.Fatal(e)
		}
		a := st.Doc.Agents["manager"]
		a.Communication = nil
		st.Doc.Agents["manager"] = a
		h.stopped[h.files.ID] = false
		if e := h.s.followDelivery(t.Context(), h.scope, st, openHandoff{h.pid, h.row(work.ID)}, time.Now()); e != nil {
			t.Fatal(e)
		}
		h.want(0, 1, work, spec.StatusUnanswered)
		if h.heard(work.ID) != 0 {
			t.Fatal(h.wire.calls)
		}
	})
	t.Run("after a week the requester is told", func(t *testing.T) {
		h := newDeliveryTest(t)
		h.stopped[h.files.ID] = true
		ask, work := h.delegate("work")
		h.deliver(time.Now().Add(8 * 24 * time.Hour))
		h.want(0, 1, work, spec.StatusUnanswered)
		h.stopped[h.files.ID] = false
		h.deliver(time.Now().Add(8 * 24 * time.Hour))
		if h.heard(work.ID) != 0 || h.row(ask.ID).Status != "pending" {
			t.Fatal(h.wire.calls)
		}
	})
	t.Run("an answer of the owner has no end date", func(t *testing.T) {
		h := newDeliveryTest(t)
		q := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "request", To: spec.Owner, Key: "q", Message: "Go?"})
		h.stopped[h.manager.ID] = true
		reply, e := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, spec.Answer{ID: q.ID, Message: "Yes"}, false)
		if e != nil {
			t.Fatal(e)
		}
		h.want(0, 0, q, "completed")
		h.stopped[h.manager.ID] = false
		h.deliver(time.Now().Add(30 * 24 * time.Hour))
		h.want(0, 0, reply, "delivered")
	})
}

func TestMessageLoopAsksOwner(t *testing.T) {
	h := newDeliveryTest(t)
	ask := oneInteraction(t, h.s, h.pid, interactionActor{user: 1}, spec.Input{Action: "receive", Agent: "manager", Key: "ask", Message: "Total?"})
	n := 0
	send := func(parent string) (spec.Interaction, error) {
		n++
		out, e := h.s.interact(t.Context(), h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "delegate", To: "files", Parent: parent, Key: fmt.Sprint("k", n), Message: "Again"})
		if e != nil {
			return spec.Interaction{}, e
		}
		return out[0], nil
	}
	fill := func(parent string) {
		t.Helper()
		for range loopLimit {
			if _, e := send(parent); e != nil {
				t.Fatal(n, e)
			}
		}
	}
	refused := func(parent, want string) {
		t.Helper()
		if _, e := send(parent); e == nil || !strings.Contains(e.Error(), want) {
			t.Fatal(e)
		}
	}
	questions := func(want int) interactionRow {
		t.Helper()
		open, e := h.s.store.ownerRequests(t.Context(), h.pid, "", 0)
		if e != nil || len(open) != want {
			t.Fatal(len(open), e)
		}
		if want == 0 {
			return interactionRow{}
		}
		return open[0]
	}
	answer := func(text string) {
		t.Helper()
		if _, e := h.s.answerOwner(t.Context(), h.pid, interactionActor{user: 1}, spec.Answer{ID: questions(1).ID, Message: text}, false); e != nil {
			t.Fatal(e)
		}
	}
	fill("")
	// A retry of a message that was sent is not a new message.
	if x := oneInteraction(t, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "delegate", To: "files", Key: "k1", Message: "Again"}); !x.Duplicate {
		t.Fatal(x)
	}
	refused("", "the owner was asked")
	refused("", "has not decided yet")
	if q := questions(1); !strings.Contains(q.Message, "after 200 messages") || len(q.Choices) != 2 {
		t.Fatal(q.Message)
	}
	// Answers always go through.
	oneInteraction(t, h.s, h.pid, interactionActor{agent: h.manager}, spec.Input{Action: "reply", Parent: ask.ID, Key: "done", Message: "42"})
	answer(loopContinue)
	fill("")
	refused("", "the owner was asked")
	answer(loopStop)
	refused("", "the owner stopped")
	questions(0)
	// A slow loop shows in the exchange, not in the hour.
	past := func() {
		h.exec("UPDATE system_interactions SET envelope=json_set(envelope,'$.created_at',?)", handoffTime(time.Now().Add(-2*time.Hour)))
	}
	past()
	fill(ask.ID)
	past()
	refused(ask.ID, "the owner was asked")
	answer(loopStop)
	past()
	refused(ask.ID, "the owner stopped")
	if _, e := send(""); e != nil {
		t.Fatal("other work goes on", e)
	}
}
