package session

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Conversation signals tell the person the bot took the message and is
// answering it: the read receipt and "typing". A reaction on the message is
// also an operation, but no message gets one for now (see fixedSignals).
//
// They go out only for a message that has a reply to send, in the attempt
// that builds the reply, between storing it and sending it: read, reaction
// (when there is one), online, typing, the route's reply_delay, the reply,
// and offline once its outcome is recorded. A retry, or a resend after a restart, only sends the
// stored reply. If the send fails and the bot showed "typing", it clears it
// ("paused"); without a connection it tries neither that nor going offline.
// A signal never stops a reply: each one has its own time limit, and one
// that fails is logged and the rest go on.
//
// "typing" needs the bot to be online: in the homelab (21/11/2026), sent from
// a device that was not online, it showed neither in a private chat nor in a
// group. So the bot marks itself online right before it, and offline again
// after the reply: while a linked device is online, WhatsApp stops sending
// notifications to the phone, and contacts may see the number "online".
// Seen from WhatsApp Web, "typing" stays for the whole wait (8 s in the
// homelab, 26/11/2026); how long it lasts in a long wait without sending it
// again is not measured.
//
// In whatsmeow the read receipt, "typing" and online or offline are single
// frames on the socket that do not wait for the server. The reaction is a
// whole message: it takes the lock every send shares and waits for the
// server, like a reply.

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
	// typing also puts the bot online for the reply, which "typing" needs.
	typing bool
}

// shown is what showSignals managed to send, for what has to be undone after
// the reply: "typing" if the send fails, online in any case.
type shown struct {
	typing, online bool
}

// fixedSignals is what every answered message gets for now, in every route.
// The reaction (👀) was an experiment: tried in the homelab on 21/11/2026, it
// showed in private chats and in groups, and it was left out of the fixed
// signals. The operation stays, for other uses such as a reaction as the
// whole reply or as a mark of how a request went.
var fixedSignals = signals{read: true, typing: true}

// fixedSignalsFor is the worker's default signalsFor: the same signals for
// every route.
func fixedSignalsFor(string) signals { return fixedSignals }

// showSignals sends the signals of saved's route for the message id in chat,
// in order: read, reaction, online, typing. It reports what went out, so it
// can be undone after the send. At shutdown the signals left are skipped and
// the reply goes out without them.
func (w *worker) showSignals(ctx context.Context, saved savedMessage, chat types.JID, id types.MessageID, base []any) (out shown) {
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
		out.online = w.signal(ctx, "online", base, func(ctx context.Context) ([]any, error) {
			return nil, w.setOnline(ctx, true)
		})
		out.typing = w.signal(ctx, "typing", base, func(ctx context.Context) ([]any, error) {
			return nil, w.setTyping(ctx, chat, true)
		})
	}
	return out
}

// clearTyping stops "typing" in chat after a send that did not go out.
func (w *worker) clearTyping(ctx context.Context, chat types.JID, base []any) {
	w.signal(ctx, "paused", base, func(ctx context.Context) ([]any, error) {
		return nil, w.setTyping(ctx, chat, false)
	})
}

// goOffline takes the bot offline again after a reply.
func (w *worker) goOffline(ctx context.Context, base []any) {
	w.signal(ctx, "offline", base, func(ctx context.Context) ([]any, error) {
		return nil, w.setOnline(ctx, false)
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

// setOnline marks the bot online, or offline. It is not tied to a chat:
// every contact allowed to see the number's presence sees it.
func (w *worker) setOnline(ctx context.Context, on bool) error {
	state := types.PresenceUnavailable
	if on {
		state = types.PresenceAvailable
	}
	return w.client.SendPresence(ctx, state)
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
