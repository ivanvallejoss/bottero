package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/ivanvallejoss/bottero/internal/connector"
	"github.com/ivanvallejoss/bottero/internal/state"
)

// queue asks the worker for an own send, as a connector does, and fails if
// it cannot be saved. The harness shows the request time in UTC.
func (h *harness) queue(destination string, chat types.JID, text string) types.MessageID {
	h.t.Helper()
	h.w.loc = time.UTC
	id, err := h.w.queueOwn(context.Background(), destination, chat, text)
	if err != nil {
		h.t.Fatalf("queueOwn: %v", err)
	}
	return id
}

// An own send goes out as plain text with the id fixed when it was queued,
// without conversation signals or reply_delay, and closes as sent.
func TestOwnSendGoesOut(t *testing.T) {
	h := newHarness(t, testConfigWithDelay)
	id := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	h.advance(2 * time.Second)
	h.pass()

	wantKinds(t, h.sender, "send")
	sends := h.sender.all()
	if s := sends[0]; s.to != pnJID(allowedPhone) || s.id != id || s.msg.GetConversation() != "Bricka caído" {
		t.Errorf("sent %q to %s with id %q, want %q to %s with id %q", s.msg.GetConversation(), s.to, s.id, "Bricka caído", pnJID(allowedPhone), id)
	}
	line := h.log.wantLine(t, "msg=decision", "outcome=sent", "kind=own", "id="+string(id), "chat="+pnJID(allowedPhone).String(),
		"destination=alertas", "late_mark=false", "attempt=1", "waited=2s")
	if strings.Contains(line, "reply_id=") || strings.Contains(line, "route=") {
		t.Errorf("an own send has no reply id and no route: %s", line)
	}
	h.wantNothingOpen()
}

// In a group the own send does not quote anything: there is no message to
// answer.
func TestOwnSendToAGroup(t *testing.T) {
	h := newHarness(t, testConfig)
	group, _ := types.ParseJID(enabledGroup)
	h.queue("grupo", group, "Bricka recuperado")
	h.pass()
	sends := h.sender.all()
	if len(sends) != 1 || sends[0].to != group || sends[0].msg.GetConversation() != "Bricka recuperado" ||
		sends[0].msg.GetExtendedTextMessage() != nil {
		t.Fatalf("sends = %v, want the text alone to the group", sends)
	}
	h.log.wantLine(t, "outcome=sent", "kind=own", "destination=grupo")
}

// The worker hears about an own send at once.
func TestQueueOwnWakesTheWorker(t *testing.T) {
	h := newHarness(t, testConfig)
	h.queue("alertas", pnJID(allowedPhone), "x")
	select {
	case <-h.w.wake:
	default:
		t.Error("queueOwn did not wake the worker")
	}
}

func TestQueueOwnReportsAStateFailure(t *testing.T) {
	h := newHarness(t, testConfig)
	h.st.Close()
	if _, err := h.w.queueOwn(context.Background(), "alertas", pnJID(allowedPhone), "x"); err == nil {
		t.Error("queueOwn with the database closed returned no error")
	}
}

// Each request is a send of its own, even with the same text.
func TestOwnSendsAreNotDeduplicated(t *testing.T) {
	h := newHarness(t, testConfig)
	first := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	second := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	h.pass()
	if first == second {
		t.Fatalf("both requests got id %q", first)
	}
	if n := len(h.sender.all()); n != 2 {
		t.Errorf("%d sends, want 2", n)
	}
}

// An own send whose first attempt goes out 15 minutes or more after the
// request starts with the time of the request, in the machine's zone.
func TestLateOwnSendStartsWithTheRequestTime(t *testing.T) {
	h := newHarness(t, testConfig)
	h.w.SetConnected(false)
	late := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	h.advance(time.Second)
	onTime := h.queue("ivan", pnJID(allowedPhone), "Bricka recuperado")
	h.advance(lateAfter - time.Second)
	h.w.SetConnected(true)
	h.pass()

	sends := h.sender.all()
	if len(sends) != 2 {
		t.Fatalf("%d sends, want 2", len(sends))
	}
	if got, want := sends[0].msg.GetConversation(), "Pedido el 19/11 a las 15:00\n\nBricka caído"; got != want {
		t.Errorf("late send = %q, want %q", got, want)
	}
	if got := sends[1].msg.GetConversation(); got != "Bricka recuperado" {
		t.Errorf("send just under 15 minutes = %q, want the text alone", got)
	}
	h.log.wantLine(t, "outcome=sent", "id="+string(late), "late_mark=true", "waited=15m0s")
	h.log.wantLine(t, "outcome=sent", "id="+string(onTime), "late_mark=false")
}

func TestRequestMarkUsesTheMachineZone(t *testing.T) {
	argentina := time.FixedZone("-03", -3*60*60)
	if got, want := requestMark(t0.In(argentina)), "Pedido el 19/11 a las 12:00"; got != want {
		t.Errorf("requestMark = %q, want %q", got, want)
	}
}

// An own send expires 24 hours after the request, like a reply.
func TestOwnSendExpires(t *testing.T) {
	h := newHarness(t, testConfig)
	id := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	h.advance(maxAge + time.Minute)
	h.pass()
	if sends := h.sender.all(); len(sends) != 0 {
		t.Fatalf("sends = %v, want none", sends)
	}
	h.log.wantLine(t, "outcome=expired", "kind=own", "id="+string(id), "destination=alertas", "age=24h1m0s")
	h.wantNothingOpen()
}

// The message is built at the first attempt: a retry sends the same text
// with the same id, without adding the request time even if it goes out
// late.
func TestOwnSendRetriesWithTheSameMessage(t *testing.T) {
	h := newHarness(t, testConfig)
	timeout := whatsmeow.ErrMessageTimedOut
	h.sender.errs = []error{timeout, timeout, timeout}
	id := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	h.advance(14 * time.Minute)

	h.pass()
	h.log.wantLine(t, "outcome=retry", "kind=own", "id="+string(id), "attempt=1")
	for _, wait := range retryWaits[:3] {
		h.advance(wait)
		h.pass()
	}
	sends := h.sender.all()
	if len(sends) != 4 {
		t.Fatalf("%d sends, want 4", len(sends))
	}
	for i, s := range sends {
		if s.id != id || s.msg.GetConversation() != "Bricka caído" {
			t.Errorf("attempt %d sent %q with id %q", i+1, s.msg.GetConversation(), s.id)
		}
	}
	h.log.wantLine(t, "outcome=sent", "kind=own", "id="+string(id), "late_mark=false", "attempt=4")
	if line := h.log.lineWith("outcome=retry", "kind=own"); strings.Contains(line, "reply_id=") {
		t.Errorf("the retry line has a reply id: %s", line)
	}
}

func TestOwnSendGivesUpOnPermanentErrors(t *testing.T) {
	h := newHarness(t, testConfig)
	h.sender.errs = []error{fmt.Errorf("%w: no LID found for %s", whatsmeow.ErrRecipientNotOnWhatsApp, allowedPhone)}
	id := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	h.pass()
	h.log.wantLine(t, "outcome=failed", "kind=own", "id="+string(id), "attempt=1", "not on WhatsApp")
	h.wantNothingOpen()
}

// Without a connection the attempt does not count, as for a reply.
func TestOwnSendWaitsForTheConnection(t *testing.T) {
	h := newHarness(t, testConfig)
	h.sender.errs = []error{whatsmeow.ErrNotConnected}
	id := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	h.pass()
	h.log.wantLine(t, "outcome=send_deferred", "kind=own", "id="+string(id))
	if j := h.openJob(); j.Attempts != 0 || !j.Sending() || j.Kind != state.Own {
		t.Errorf("after a send with no connection: %+v", j)
	}
	h.pass()
	h.log.wantLine(t, "outcome=sent", "kind=own", "id="+string(id), "attempt=1")
	wantKinds(t, h.sender, "send", "send")
}

// After a restart, an own send that was sending goes out again with its
// message and id.
func TestOwnSendResendsAfterARestart(t *testing.T) {
	h := newHarness(t, testConfig)
	h.sender.errs = []error{whatsmeow.ErrMessageTimedOut}
	id := h.queue("alertas", pnJID(allowedPhone), "Bricka caído")
	h.pass()

	h.restart(testConfig)
	h.advance(retryWaits[0])
	h.pass()
	sends := h.sender.all()
	if len(sends) != 2 || sends[1].id != id || sends[1].msg.GetConversation() != "Bricka caído" {
		t.Fatalf("sends = %v, want the same message again with id %q", sends, id)
	}
	h.log.wantLine(t, "outcome=sent", "kind=own", "id="+string(id), "destination=alertas", "attempt=2")
}

// A reply and an own send to the same group do not wait for each other; two
// own sends to the same destination go in order: a fall before its
// recovery, even when the fall waits for a retry.
func TestOwnSendsAndRepliesKeepTheirOwnOrder(t *testing.T) {
	h := newHarness(t, testConfig)
	group, _ := types.ParseJID(enabledGroup)
	timeout := whatsmeow.ErrMessageTimedOut
	// The reply fails once, then the fall.
	h.sender.errs = []error{timeout, timeout}
	h.receive(h.groupTag(enabledGroup, "R1", "ping"))
	h.receive(h.groupTag(enabledGroup, "R2", "ping"))
	fall := h.queue("grupo", group, "caído")
	recovery := h.queue("grupo", group, "recuperado")

	h.pass()
	h.advance(retryWaits[0])
	h.pass()
	h.advance(retryWaits[0])
	h.pass()

	var order []string
	for _, s := range h.sender.all() {
		if q := s.msg.GetExtendedTextMessage().GetContextInfo().GetStanzaID(); q != "" {
			order = append(order, q)
			continue
		}
		order = append(order, s.msg.GetConversation())
	}
	// R1 fails and R2 waits behind it; the fall goes ahead, fails, and the
	// recovery waits behind it. Then R1 and R2, then the fall and the
	// recovery.
	want := []string{"R1", "caído", "R1", "R2", "caído", "recuperado"}
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Errorf("send order = %v, want %v", order, want)
	}
	h.log.wantLine(t, "outcome=sent", "id="+string(fall), "attempt=2")
	h.log.wantLine(t, "outcome=sent", "id="+string(recovery), "attempt=1")
	h.wantNothingOpen()
}

// A stored own send that cannot be read closes as failed.
func TestOwnSendUnusable(t *testing.T) {
	h := newHarness(t, testConfig)
	if err := h.st.SaveOwn(context.Background(), state.OwnSend{
		Chat: pnJID(allowedPhone).String(), ID: "3EB0BROKEN", Requested: h.clock(), Content: []byte("not json"),
	}); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.log.wantLine(t, "outcome=failed", "kind=own", "id=3EB0BROKEN", "decode own send")
	h.wantNothingOpen()
	if n := len(h.sender.all()); n != 0 {
		t.Errorf("%d sends, want 0", n)
	}
}

// The replies' decision lines say their kind too, from the inbox on.
func TestRepliesSayTheirKind(t *testing.T) {
	h := newHarness(t, testConfig)
	h.receive(h.privateText("3A01", "ping"))
	h.pass()
	h.log.wantLine(t, "outcome=queued", "kind=reply", "id=3A01")
	h.log.wantLine(t, "outcome=replied", "kind=reply", "id=3A01", "reply_id=")
}

// testConfigWithDestinations is testConfig with two destinations: the
// allowed person and the enabled group.
const testConfigWithDestinations = `{
	"routes": {
		"main": {
			"people": ["` + allowedPhone + `"],
			"groups": ["` + enabledGroup + `"],
			"rules": {"keywords": {"ping": "pong"}}
		}
	},
	"destinations": {"alertas": "` + allowedPhone + `", "grupo": "` + enabledGroup + `"}
}`

// The connector's requests name a destination: it is resolved when the
// request arrives and the send is saved with its chat.
func TestOwnRequestsResolveTheDestination(t *testing.T) {
	h := newHarness(t, testConfigWithDestinations)
	queue := ownRequests(loadConfig(t, testConfigWithDestinations), h.w)

	id, err := queue(context.Background(), "alertas", "Bricka caído")
	if err != nil {
		t.Fatal(err)
	}
	j := h.openJob()
	if j.MessageID != id || j.Chat != pnJID(allowedPhone).String() || j.Kind != state.Own {
		t.Errorf("saved %+v, want an own send to %s with id %q", j, pnJID(allowedPhone), id)
	}
	if err := h.st.Finish(context.Background(), j.Seq, "test", h.clock()); err != nil {
		t.Fatal(err)
	}

	if _, err := queue(context.Background(), "grupo", "Bricka caído"); err != nil {
		t.Fatal(err)
	}
	if j := h.openJob(); j.Chat != enabledGroup {
		t.Errorf("saved to %s, want the group %s", j.Chat, enabledGroup)
	}
	h.pass()
	h.log.wantLine(t, "outcome=sent", "kind=own", "destination=grupo")

	if _, err := queue(context.Background(), "otro", "x"); !errors.Is(err, connector.ErrUnknownDestination) {
		t.Errorf("unknown destination: err = %v, want ErrUnknownDestination", err)
	}
	h.wantNothingOpen()
}

// From the request to the send: the id the connector answers with is the
// id the message goes out with, and all the lines carry it.
func TestFromTheConnectorToTheSend(t *testing.T) {
	h := newHarness(t, testConfigWithDestinations)
	conn := connector.New("127.0.0.1:0", ownRequests(loadConfig(t, testConfigWithDestinations), h.w),
		slog.New(slog.NewTextHandler(h.log, nil)))
	rec := httptest.NewRecorder()
	conn.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/send/alertas", strings.NewReader("Bricka caído\n")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code = %d, want 202", rec.Code)
	}
	id := strings.TrimSpace(rec.Body.String())
	h.pass()

	sends := h.sender.all()
	if len(sends) != 1 || string(sends[0].id) != id || sends[0].msg.GetConversation() != "Bricka caído" || sends[0].to != pnJID(allowedPhone) {
		t.Fatalf("sends = %v, want Bricka caído to %s with id %q", sends, pnJID(allowedPhone), id)
	}
	h.log.wantLine(t, "component=connector", "outcome=queued", "id="+id, "destination=alertas")
	h.log.wantLine(t, "component=responder", "outcome=sent", "kind=own", "id="+id, "destination=alertas")
}
