package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/ivanvallejoss/bottero/internal/config"
	"github.com/ivanvallejoss/bottero/internal/connector"
	"github.com/ivanvallejoss/bottero/internal/state"
)

// Own sends are the messages the bot sends on its own initiative, when
// another program asks for them through a connector. They go only to the
// destinations of the configuration, the owner's chats.
//
// An own send takes the same path as a reply: it is saved with the id it
// goes out with, the first attempt stores the message before sending it, and
// it is retried in the same way. It has no received message, so it gets no
// conversation signals and no reply_delay, and it has no route.
//
// It expires like a reply, maxAge after the request. If its first attempt
// goes out lateAfter or more after the request, the text starts with the
// time of the request: WhatsApp shows only the time of the send, and there is
// no earlier message in the chat that shows when it was asked for.

// queueOwn saves text to send on the bot's own initiative to chat, the chat
// of the destination named destination, and wakes the worker. It fixes the
// id the message goes out with and returns it. It does not look at the
// configuration: it gets the chat resolved, so anything in the bot that has a
// chat can ask for a send, whatever decides it.
//
// The save does not stop if ctx ends: once it starts, the request is either
// stored or not, and the caller learns which.
func (w *worker) queueOwn(ctx context.Context, destination string, chat types.JID, text string) (types.MessageID, error) {
	content, err := encode(savedOwn{Destination: destination, Text: text})
	if err != nil {
		return "", fmt.Errorf("encode own send: %w", err)
	}
	id := w.client.GenerateMessageID()
	if err := w.store.SaveOwn(context.WithoutCancel(ctx), state.OwnSend{
		Chat: chat.String(), ID: string(id), Requested: w.now(), Content: content,
	}); err != nil {
		return "", err
	}
	w.Wake()
	return id, nil
}

// ownRequests is what the connector calls for each request: it resolves the
// destination's name with the configuration, when the request arrives, and
// queues the send with the chat already resolved. A name the configuration
// does not have is connector.ErrUnknownDestination.
func ownRequests(cfg *config.Config, w *worker) connector.Queue {
	return func(ctx context.Context, destination, text string) (string, error) {
		d, ok := cfg.Destination(destination)
		if !ok {
			return "", connector.ErrUnknownDestination
		}
		chat, err := destinationChat(d)
		if err != nil {
			return "", err
		}
		id, err := w.queueOwn(ctx, d.Name, chat, text)
		return string(id), err
	}
}

// destinationChat is the chat of a destination: the private chat with the
// person's number, or the group. whatsmeow sends to a number through its LID
// on its own, asking the server for it if it does not have it.
func destinationChat(d config.Destination) (types.JID, error) {
	if d.Group {
		return types.ParseJID(d.Value)
	}
	return types.NewJID(d.Value, types.DefaultUserServer), nil
}

// attendOwn takes an own send through to its outcome, or to its next
// attempt. The first attempt builds the message, which every later attempt
// sends again.
func (w *worker) attendOwn(ctx context.Context, job state.Job) result {
	db := context.WithoutCancel(ctx)
	base := []any{"kind", string(state.Own), "id", job.MessageID, "chat", job.Chat}

	own, err := decodeOwn(job.Content)
	if err != nil {
		return w.finish(db, job, "failed", base, []any{"err", err})
	}
	base = append(base, "destination", own.Destination)

	if age := w.now().Sub(job.Sent); age > maxAge {
		return w.finish(db, job, "expired", base, []any{"age", age.Round(time.Second).String()})
	}

	built, err := w.prepareOwn(db, &job, own)
	var unusable unusableError
	if errors.As(err, &unusable) {
		return w.finish(db, job, "failed", base, []any{"err", err})
	}
	if err != nil {
		w.log.Error("decision", concat([]any{"outcome", "state_error"}, base, []any{"err", err})...)
		return stateFailed
	}

	out := &waE2E.Message{}
	if err := proto.Unmarshal(built.Message, out); err != nil {
		return w.finish(db, job, "failed", base, []any{"err", err})
	}
	chat, err := types.ParseJID(job.Chat)
	if err != nil {
		return w.finish(db, job, "failed", base, []any{"err", err})
	}
	return w.deliver(ctx, job, chat, out, built, base, nil, &shown{})
}

// prepareOwn returns the message to send for an own send. The first time,
// it builds it, with the time of the request first if it goes out late, and
// stores it before anything is sent; its id is the one fixed when the
// request was saved. Later attempts, also after a restart, get the stored
// one. Any error other than an unusableError comes from the state database.
func (w *worker) prepareOwn(db context.Context, job *state.Job, own savedOwn) (builtReply, error) {
	if job.Sending() {
		built, err := decodeBuilt(job.Reply)
		if err != nil {
			return builtReply{}, unusableError{err}
		}
		return built, nil
	}

	text := own.Text
	late := w.now().Sub(job.Sent) >= lateAfter
	if late {
		text = requestMark(job.Sent.In(w.loc)) + "\n\n" + text
	}
	body, err := proto.Marshal(&waE2E.Message{Conversation: &text})
	if err != nil {
		return builtReply{}, unusableError{err}
	}
	built := builtReply{Message: body, Outcome: "sent", LateMark: late}
	enc, err := encode(built)
	if err != nil {
		return builtReply{}, unusableError{err}
	}
	if err := w.store.MarkSending(db, job.Seq, job.MessageID, enc); err != nil {
		return builtReply{}, err
	}
	job.ReplyID = job.MessageID
	return built, nil
}

// requestMark is the line a late own send starts with: when it was asked
// for. It is fixed: there is no route to take it from.
func requestMark(requested time.Time) string {
	return "Pedido el " + requested.Format("02/01") + " a las " + requested.Format("15:04")
}
