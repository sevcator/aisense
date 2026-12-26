package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"aisense/internal/protocol"
)

// Once a stream reaches the client it can no longer fail over. Its opening is
// therefore held back until it shows a real answer — a tool call, reasoning, or
// more text than a provider notice — so that a notice sent as an answer, an
// error event after message_start, or a stream with nothing in it still goes to
// the next upstream. A notice arrives whole within milliseconds; a real stream
// is held no longer than streamHoldTime after meaningful output appears.
// Metadata-only streams stay uncommitted until the response-start deadline.
var (
	streamHoldTime  = 800 * time.Millisecond
	streamHoldBytes = 256 << 10
)

// errEmptyStream is a stream that ended without an answer: no text, no tool
// call and no finish reason.
var errEmptyStream = errors.New("the upstream ended the stream without an answer")

var errUnconvertibleStream = errors.New("the upstream stream opening cannot be translated")

// A held prefix may end halfway through a frame. Check only complete frames;
// the live converter will handle the partial frame once the rest arrives.
func preflightConvertedStream(from string, held []byte) error {
	stream := &protocol.Stream{From: from}
	for len(held) > 0 {
		end, delimiter := bytes.Index(held, []byte("\n\n")), 2
		if crlf := bytes.Index(held, []byte("\r\n\r\n")); crlf >= 0 && (end < 0 || crlf < end) {
			end, delimiter = crlf, 4
		}
		if end < 0 {
			return nil
		}
		if _, err := stream.Feed(held[:end+delimiter]); err != nil {
			return err
		}
		if stream.Complete() {
			return nil
		}
		held = held[end+delimiter:]
	}
	return nil
}

type readResult struct {
	data []byte
	err  error
}

// heldBody replays what was held back, then the read still in flight when the
// hold ended, then the rest of the body.
type heldBody struct {
	prefix  []byte
	pending chan readResult
	err     error
	body    io.Reader
}

func (h *heldBody) Read(p []byte) (int, error) {
	for len(h.prefix) == 0 {
		switch {
		case h.pending != nil:
			res := <-h.pending
			h.pending, h.prefix, h.err = nil, res.data, res.err
		case h.err != nil:
			return 0, h.err
		default:
			return h.body.Read(p)
		}
	}
	n := copy(p, h.prefix)
	h.prefix = h.prefix[n:]
	return n, nil
}

// holdStream reads the opening of a stream until it shows a real answer, the
// stream ends, or useful output has arrived and streamHoldTime passes.
// complete reports EOF or a terminal event within the hold. The reader replays
// everything, held or still in flight, followed by the rest of the stream.
func holdStream(ctx context.Context, body io.Reader) (held []byte, complete bool, rest io.Reader, err error) {
	deadline := time.NewTimer(streamHoldTime)
	defer deadline.Stop()
	timer := deadline.C
	elapsed := false
	var buf bytes.Buffer
	var progress streamProgress
	for {
		pending := make(chan readResult, 1)
		go func() {
			chunk := make([]byte, 32<<10)
			n, err := body.Read(chunk)
			pending <- readResult{chunk[:n], err}
		}()
		for {
			select {
			case res := <-pending:
				buf.Write(res.data)
				if res.err != nil && res.err != io.EOF {
					if progress.answer && len(buf.Bytes()) > 0 {
						// The answer already started; the cut happened mid-stream.
						// Commit what the client may have and let the resume path
						// continue from it instead of discarding the opening and
						// retrying from scratch (which would duplicate output).
						return buf.Bytes(), false, &heldBody{prefix: buf.Bytes(), err: res.err, body: body}, nil
					}
					return buf.Bytes(), false, nil, res.err
				}
				if err := progress.feed(res.data); err != nil {
					return buf.Bytes(), false, nil, err
				}
				if res.err != nil {
					return buf.Bytes(), true, &heldBody{prefix: buf.Bytes(), err: res.err, body: body}, nil
				}
				if progress.terminal {
					return buf.Bytes(), true, &heldBody{prefix: buf.Bytes(), body: body}, nil
				}
				if !progress.answer && (buf.Len() >= streamFrameLimit || buf.Len()-len(progress.pending) >= streamHoldBytes) {
					return buf.Bytes(), false, nil, errStreamOpeningTooLarge
				}
				if progress.answer && (elapsed || buf.Len() >= streamHoldBytes || showsAnswer(buf.Bytes())) {
					reply := streamReply(buf.Bytes())
					if invalidStreamOpening(reply) {
						return buf.Bytes(), true, &heldBody{prefix: buf.Bytes(), body: body}, nil
					}
					if !looksLikeDisguisedErrorPrefix(reply.text) {
						return buf.Bytes(), false, &heldBody{prefix: buf.Bytes(), body: body}, nil
					}
					// The opening still looks like an upstream error split across
					// chunks; keep reading before committing to the client.
				}
			case <-timer:
				timer, elapsed = nil, true
				if progress.answer {
					reply := streamReply(buf.Bytes())
					if invalidStreamOpening(reply) {
						return buf.Bytes(), true, &heldBody{prefix: buf.Bytes(), body: body}, nil
					}
					if !looksLikeDisguisedErrorPrefix(reply.text) {
						return buf.Bytes(), false, &heldBody{prefix: buf.Bytes(), pending: pending, body: body}, nil
					}
					continue // still a possible error message; keep the read in flight
				}
				continue // keep this read in flight; never read the body concurrently
			case <-ctx.Done():
				return buf.Bytes(), false, nil, ctx.Err()
			}
			break
		}
	}
}

// showsAnswer reports a stream opening that no notice looks like.
func showsAnswer(stream []byte) bool {
	reply := streamReply(stream)
	return len(reply.calls) > 0 || strings.TrimSpace(reply.reasoning) != "" || utf8.RuneCountInString(reply.text) > cannedNoticeRunes
}

// streamWithoutAnswer reports a whole stream that said nothing: no text, no
// reasoning, no tool call and no finish reason.
func streamWithoutAnswer(stream []byte) bool {
	var progress streamProgress
	_ = progress.feed(stream)
	return !progress.answer
}
