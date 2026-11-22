package session

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Conversation signals tell the person the bot took the message and is
// answering it: the read receipt, a reaction on the message and "typing".
//
// They go out only for a message that has a reply to send, in the attempt
// that builds the reply, between storing it and sending it: read, reaction,
// typing, the route's reply_delay, and then the reply. A retry, or a resend
// after a restart, only sends the stored reply. If the send fails and the bot
// showed "typing", it clears it ("paused"); without a connection it does not
// try. A signal never stops a reply: each one has its own time limit, and one
// that fails is logged and the rest go on.
//
// In whatsmeow the read receipt and "typing" are single frames on the socket
// that do not wait for the server. The reaction is a whole message: it takes
// the lock every send shares and waits for the server, like a reply. The bot
// never marks itself online: while a linked device is online, WhatsApp stops
// sending notifications to the phone.

// signalTimeout bounds each signal: it is the most one signal can delay a
// reply.
const signalTimeout = 10 * time.Second

// signals says which conversation signals a message gets. Each signal is an
// operation of the worker that does not depend on the configuration; the
// worker's signalsFor chooses them for each message.
type signals struct {
	read bool
	// reaction is the emoji; "" for no reaction.
	reaction string
	typing   bool
}

// fixedSignals is what every answered message gets for now, in every route.
// The reaction is an experiment: it marks on the message itself which one
// the bot took, which in a group neither the read receipt (only the author
// gets it) nor "typing" (it does not say which message) do.
var fixedSignals = signals{read: true, reaction: "👀", typing: true}

// fixedSignalsFor is the worker's default signalsFor: the same signals for
// every route.
func fixedSignalsFor(string) signals { return fixedSignals }

// showSignals sends the signals of saved's route for the message id in chat,
// in order: read, reaction, typing. It reports whether "typing" went out, so
// a failed send can clear it. At shutdown the signals left are skipped and
// the reply goes out without them.
func (w *worker) showSignals(ctx context.Context, saved savedMessage, chat types.JID, id types.MessageID, base []any) (typing bool) {
	sig := w.signalsFor(saved.Route)
	sender, senderErr := saved.sender(chat)
	if sig.read {
		w.signal(ctx, "read", base, func(ctx context.Context) ([]any, error) {
			if senderErr != nil {
				return nil, senderErr
			}
			return nil, w.markRead(ctx, chat, sender, id)
		})
	}
	if sig.reaction != "" {
		w.signal(ctx, "reaction", base, func(ctx context.Context) ([]any, error) {
			attrs := []any{"emoji", sig.reaction}
			if senderErr != nil {
				return attrs, senderErr
			}
			reactionID, err := w.react(ctx, chat, sender, id, sig.reaction)
			if reactionID != "" {
				attrs = append(attrs, "reaction_id", reactionID)
			}
			return attrs, err
		})
	}
	if sig.typing {
		typing = w.signal(ctx, "typing", base, func(ctx context.Context) ([]any, error) {
			return nil, w.setTyping(ctx, chat, true)
		})
	}
	return typing
}

// clearTyping stops "typing" in chat after a send that did not go out.
func (w *worker) clearTyping(ctx context.Context, chat types.JID, base []any) {
	w.signal(ctx, "paused", base, func(ctx context.Context) ([]any, error) {
		return nil, w.setTyping(ctx, chat, false)
	})
}

// markRead marks the message id, sent by sender in chat, as read.
func (w *worker) markRead(ctx context.Context, chat, sender types.JID, id types.MessageID) error {
	return w.client.MarkRead(ctx, []types.MessageID{id}, w.now(), chat, sender)
}

// react puts emoji on the message id, sent by sender in chat, and returns the
// id of the reaction message. A new reaction replaces the bot's previous one
// on that message; "" removes it.
func (w *worker) react(ctx context.Context, chat, sender types.JID, id types.MessageID, emoji string) (types.MessageID, error) {
	resp, err := w.client.SendMessage(ctx, chat, w.client.BuildReaction(chat, sender, id, emoji))
	return resp.ID, err
}

// setTyping shows "typing" in chat, or stops showing it.
func (w *worker) setTyping(ctx context.Context, chat types.JID, on bool) error {
	state := types.ChatPresencePaused
	if on {
		state = types.ChatPresenceComposing
	}
	return w.client.SendChatPresence(ctx, chat, state, types.ChatPresenceMediaText)
}

// signal runs one signal within signalTimeout and logs it, sent or failed,
// with how long it took. do returns the attributes the line adds. It reports
// whether the signal went out. When ctx has ended (shutdown) it does nothing.
func (w *worker) signal(ctx context.Context, name string, base []any, do func(context.Context) ([]any, error)) bool {
	if ctx.Err() != nil {
		return false
	}
	sctx, cancel := context.WithTimeout(ctx, signalTimeout)
	start := time.Now()
	extra, err := do(sctx)
	took := time.Since(start).Round(time.Microsecond)
	cancel()

	line := concat([]any{"signal", name}, base, extra, []any{"took", took})
	if err != nil {
		w.log.Warn("signal", concat([]any{"outcome", "failed"}, line, []any{"err", err})...)
		return false
	}
	w.log.Info("signal", concat([]any{"outcome", "sent"}, line)...)
	return true
}

// waitFor waits d, or until ctx ends: at shutdown the reply goes out without
// waiting the rest of its delay.
func waitFor(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
