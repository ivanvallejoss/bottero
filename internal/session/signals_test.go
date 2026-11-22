package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/ivanvallejoss/bottero/internal/state"
)

// testConfigWithDelay is testConfig with a reply_delay of 8 s.
const testConfigWithDelay = `{
	"routes": {
		"main": {
			"people": ["` + allowedPhone + `"],
			"groups": ["` + enabledGroup + `"],
			"rules": {"keywords": {"ping": "pong"}, "default_reply": "No entendí.", "reply_delay": "8s"}
		}
	}
}`

func wantKinds(t *testing.T, f *fakeSender, want ...string) {
	t.Helper()
	if got := f.kinds(); !slices.Equal(got, want) {
		t.Errorf("calls = %v, want %v", got, want)
	}
}

// In a private chat the bot marks the message read, reacts to it and shows
// "typing", in that order, and then replies. The receipt and the reaction
// name the person as the sender, so the reaction key says the message is not
// the bot's own.
func TestSignalsGoBeforeThePrivateReply(t *testing.T) {
	h := newHarness(t, testConfig)
	h.receive(h.privateText("3A01", "ping"))
	h.pass()

	wantKinds(t, h.sender, "read", "reaction", "typing", "send")
	chat := lidJID(allowedLID)

	read := h.sender.callsOf("read")[0]
	if read.chat != chat || read.sender != chat || !slices.Equal(read.ids, []types.MessageID{"3A01"}) {
		t.Errorf("read receipt for %v in %s from %s", read.ids, read.chat, read.sender)
	}
	reaction := h.sender.callsOf("reaction")[0]
	key := reaction.key
	if reaction.chat != chat || reaction.emoji != "👀" || key.GetRemoteJID() != chat.String() ||
		key.GetID() != "3A01" || key.GetFromMe() || key.GetParticipant() != "" {
		t.Errorf("reaction %q in %s with key %v", reaction.emoji, reaction.chat, key)
	}
	if typing := h.sender.callsOf("typing")[0]; typing.chat != chat {
		t.Errorf(`"typing" in %s`, typing.chat)
	}

	h.log.wantLine(t, "msg=signal", "outcome=sent", "signal=read", "id=3A01", "route=main", "took=")
	h.log.wantLine(t, "msg=signal", "outcome=sent", "signal=reaction", "id=3A01", "emoji=👀", "reaction_id=3EB0REACT", "took=")
	h.log.wantLine(t, "msg=signal", "outcome=sent", "signal=typing", "id=3A01", "took=")
	h.log.wantLine(t, "outcome=replied", "id=3A01", "send_took=")
	if n := h.log.count("msg=signal"); n != 3 {
		t.Errorf("%d signal lines, want 3", n)
	}
}

// In a group the receipt and the reaction name the author, and "typing"
// goes to the group.
func TestSignalsNameTheAuthorInGroups(t *testing.T) {
	h := newHarness(t, testConfig)
	h.receive(h.groupTag(enabledGroup, "3A02", "ping"))
	h.pass()

	wantKinds(t, h.sender, "read", "reaction", "typing", "send")
	group, _ := types.ParseJID(enabledGroup)
	author := lidJID(otherLID)

	if read := h.sender.callsOf("read")[0]; read.chat != group || read.sender != author {
		t.Errorf("read receipt in %s from %s, want %s from %s", read.chat, read.sender, group, author)
	}
	key := h.sender.callsOf("reaction")[0].key
	if key.GetRemoteJID() != enabledGroup || key.GetID() != "3A02" || key.GetFromMe() || key.GetParticipant() != author.String() {
		t.Errorf("reaction key = %v, want the group, the message and its author", key)
	}
	if typing := h.sender.callsOf("typing")[0]; typing.chat != group {
		t.Errorf(`"typing" in %s, want the group`, typing.chat)
	}
}

// A file confirmation gets the same signals as a reply.
func TestSignalsGoBeforeAFileConfirmation(t *testing.T) {
	h := newHarness(t, testConfig)
	h.receive(h.privateImage("3A03"))
	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "send")
	h.log.wantLine(t, "outcome=file_ack", "id=3A03", "send_took=")
}

// A message that ends without a reply gets no signal: expired, without a
// match, or whose route is gone.
func TestNoSignalsWithoutAReply(t *testing.T) {
	t.Run("expired", func(t *testing.T) {
		h := newHarness(t, testConfig)
		old := h.privateText("3A04", "ping")
		old.Info.Timestamp = h.clock().Add(-maxAge - time.Minute)
		h.receive(old)
		h.pass()
		h.log.wantLine(t, "outcome=expired", "id=3A04")
		wantKinds(t, h.sender)
	})
	t.Run("no match", func(t *testing.T) {
		h := newHarness(t, testConfigWithoutDefault)
		h.receive(h.privateText("3A05", "hola"))
		h.pass()
		h.log.wantLine(t, "outcome=no_match", "id=3A05")
		wantKinds(t, h.sender)
	})
	t.Run("route gone", func(t *testing.T) {
		h := newHarness(t, testConfig)
		h.receive(h.privateText("3A06", "ping"))
		h.restart(`{"routes": {"otra": {"people": ["` + allowedPhone + `"], "rules": {"keywords": {"ping": "pong"}}}}}`)
		h.pass()
		h.log.wantLine(t, "outcome=route_missing", "id=3A06")
		wantKinds(t, h.sender)
	})
}

// A signal that fails is logged and the reply goes out anyway.
func TestAFailedSignalDoesNotStopTheReply(t *testing.T) {
	h := newHarness(t, testConfig)
	h.sender.readErr = errors.New("read failed")
	h.sender.reactErrs = []error{fmt.Errorf("send: %w", whatsmeow.ErrMessageTimedOut)}
	h.sender.typingErr = whatsmeow.ErrNotConnected
	h.receive(h.privateText("3A07", "ping"))
	h.pass()

	wantKinds(t, h.sender, "read", "reaction", "typing", "send")
	h.log.wantLine(t, "msg=signal", "level=WARN", "outcome=failed", "signal=read", "id=3A07", "took=", "err=\"read failed\"")
	h.log.wantLine(t, "msg=signal", "level=WARN", "outcome=failed", "signal=reaction", "emoji=👀", "timed out")
	h.log.wantLine(t, "msg=signal", "level=WARN", "outcome=failed", "signal=typing", "websocket not connected")
	h.log.wantLine(t, "outcome=replied", "id=3A07", "attempt=1")
	h.wantNothingOpen()
}

// A group message saved without its author cannot be marked read nor get a
// reaction; "typing" and the reply still go out.
func TestGroupMessageWithoutAuthor(t *testing.T) {
	h := newHarness(t, testConfig)
	saved := savedMessage{Route: "main", Group: true, Text: "ping"}
	content, err := encode(saved)
	if err != nil {
		t.Fatal(err)
	}
	in := state.Incoming{Chat: enabledGroup, MessageID: "3A08", Sent: h.clock(), Received: h.clock(), Content: content}
	if _, err := h.st.Save(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	h.pass()
	wantKinds(t, h.sender, "typing", "send")
	h.log.wantLine(t, "outcome=failed", "signal=read", "saved without its author")
	h.log.wantLine(t, "outcome=failed", "signal=reaction", "saved without its author")
}

// A retry only resends the stored reply: no signal, no delay. The failed
// attempt clears the "typing" it showed.
func TestRetriesResendWithoutSignals(t *testing.T) {
	h := newHarness(t, testConfigWithDelay)
	h.sender.errs = []error{fmt.Errorf("send: %w", whatsmeow.ErrMessageTimedOut)}
	h.receive(h.privateText("3A09", "ping"))
	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "wait", "send", "paused")
	h.log.wantLine(t, "msg=signal", "outcome=sent", "signal=paused", "id=3A09")
	h.log.wantLine(t, "outcome=retry", "id=3A09", "attempt=1")

	h.advance(retryWaits[0])
	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "wait", "send", "paused", "send")
	h.log.wantLine(t, "outcome=replied", "id=3A09", "attempt=2")
}

// A reply that was stored before a restart goes out at once, without
// signals.
func TestResendAfterARestartHasNoSignals(t *testing.T) {
	h := newHarness(t, testConfig)
	h.sender.errs = []error{whatsmeow.ErrMessageTimedOut}
	h.receive(h.privateText("3A0A", "ping"))
	h.pass()
	h.restart(testConfig)
	h.advance(retryWaits[0])
	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "send", "paused", "send")
}

// A permanent failure also clears "typing".
func TestPermanentFailureClearsTyping(t *testing.T) {
	h := newHarness(t, testConfig)
	h.sender.errs = []error{fmt.Errorf("failed to get group members: %w", whatsmeow.ErrNotInGroup)}
	h.receive(h.groupTag(enabledGroup, "3A0B", "ping"))
	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "send", "paused")
	h.log.wantLine(t, "outcome=failed", "id=3A0B", "attempt=1")
}

// Without a connection the bot does not try to clear "typing"; when the
// connection is back, the reply goes out without signals.
func TestNoConnectionLeavesTheSignalsAlone(t *testing.T) {
	h := newHarness(t, testConfig)
	h.sender.errs = []error{whatsmeow.ErrNotConnected}
	h.receive(h.privateText("3A0C", "ping"))
	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "send")
	h.log.wantLine(t, "outcome=send_deferred", "id=3A0C")

	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "send", "send")
	h.log.wantLine(t, "outcome=replied", "id=3A0C", "attempt=1")
}

// "typing" also stays off when it did not go out, even if the send fails.
func TestNoPausedWhenTypingFailed(t *testing.T) {
	h := newHarness(t, testConfig)
	h.sender.typingErr = errors.New("typing failed")
	h.sender.errs = []error{whatsmeow.ErrMessageTimedOut}
	h.receive(h.privateText("3A0D", "ping"))
	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "send")
}

// The route's reply_delay goes between "typing" and the send, and counts in
// waited.
func TestReplyDelayWaitsAfterTyping(t *testing.T) {
	h := newHarness(t, testConfigWithDelay)
	h.receive(h.privateText("3A0E", "ping"))
	h.pass()
	wantKinds(t, h.sender, "read", "reaction", "typing", "wait", "send")
	if waits := h.sender.callsOf("wait"); waits[0].delay != 8*time.Second {
		t.Errorf("waited %v, want 8s", waits[0].delay)
	}
	h.log.wantLine(t, "outcome=replied", "id=3A0E", "waited=8s")
}

// signalsFor chooses the signals of each message; a route can go without
// some of them.
func TestSignalsForChoosesTheSignals(t *testing.T) {
	h := newHarness(t, testConfig)
	var routes []string
	h.w.signalsFor = func(route string) signals {
		routes = append(routes, route)
		return signals{typing: true}
	}
	h.receive(h.privateText("3A0F", "ping"))
	h.pass()
	wantKinds(t, h.sender, "typing", "send")
	if !slices.Equal(routes, []string{"main"}) {
		t.Errorf("signalsFor asked for %v, want [main]", routes)
	}
}

// With real time: at shutdown the reply_delay is cut short, and the reply
// goes out and is recorded before run returns.
func TestShutdownCutsTheReplyDelay(t *testing.T) {
	h := newHarness(t, `{"routes": {"main": {"people": ["`+allowedPhone+`"], "rules": {"keywords": {"ping": "pong"}, "reply_delay": "1m"}}}}`)
	h.w.now = time.Now
	h.in.now = time.Now
	h.w.wait = waitFor
	h.in.onSaved = h.w.Wake
	h.sender.typed = make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.w.run(ctx)
	}()

	evt := h.privateText("3A10", "ping")
	evt.Info.Timestamp = time.Now()
	h.receive(evt)
	select {
	case <-h.sender.typed:
	case <-time.After(2 * time.Second):
		t.Fatal(`"typing" was not shown`)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return; the delay was not cut")
	}
	if sends := h.sender.all(); len(sends) != 1 || sends[0].msg.GetConversation() != "pong" {
		t.Fatalf("sends = %v, want the reply", sends)
	}
	h.log.wantLine(t, "outcome=replied", "id=3A10")
	h.wantNothingOpen()
}

func TestWaitForEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	waitFor(ctx, time.Minute)
	if d := time.Since(start); d > time.Second {
		t.Errorf("waitFor with an ended context took %v", d)
	}
	start = time.Now()
	waitFor(context.Background(), 20*time.Millisecond)
	if d := time.Since(start); d < 20*time.Millisecond {
		t.Errorf("waitFor(20ms) returned after %v", d)
	}
}
