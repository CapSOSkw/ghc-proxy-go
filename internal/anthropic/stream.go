package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
	"github.com/CapSOSkw/ghc-proxy-go/internal/sse"
)

// One writer owns the response throughout, including pings while Do waits
// for headers and while the upstream is silent between events.
func serveStream(w http.ResponseWriter, ctx context.Context, send func(context.Context) (*http.Response, error), direct bool, model string, interval time.Duration) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type update struct {
		resp  *http.Response
		event sse.Event
		err   error
	}
	updates := make(chan update)
	go func() {
		resp, err := send(ctx)
		select {
		case updates <- update{resp: resp, err: err}:
		case <-ctx.Done():
			if resp != nil {
				resp.Body.Close()
			}
			return
		}
		if err != nil || resp.StatusCode/100 != 2 {
			return
		}
		reader := sse.NewReader(resp.Body)
		for {
			ev, err := reader.Next()
			select {
			case updates <- update{event: ev, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	s := sse.NewWriter(w)
	// A ping can commit downstream headers before upstream responds.
	gotResponse := false
	meta := core.MetaFrom(ctx)
	chat := chatStream{model: model, writer: s}
	var tokens usage
	var ping <-chan time.Time
	var timer *time.Timer
	if interval > 0 {
		timer = time.NewTimer(interval)
		defer timer.Stop()
		ping = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping:
			if s.Event("ping", []byte(`{"type": "ping"}`)) != nil {
				return
			}
		case u := <-updates:
			switch {
			case u.resp != nil:
				if u.resp.StatusCode/100 != 2 {
					upstreamError(w, s, u.resp, u.err)
					return
				}
				gotResponse = true
				defer u.resp.Body.Close()
				if s.Start(u.resp.StatusCode) != nil {
					return
				}
			case (u.err == io.EOF && gotResponse) || u.event.IsDone():
				if !direct {
					chat.finish()
				}
				return
			case u.err != nil:
				upstreamError(w, s, nil, u.err)
				return
			default:
				ev := u.event
				chunk, err := httpx.Decode(ev.Data)
				if direct {
					tokens.update(meta, obj(obj(chunk["message"])["usage"]), true)
					tokens.update(meta, obj(chunk["usage"]), true)
					frame := sse.Frame(ev.Event, ev.Data)
					if ev.ID != "" {
						frame = append([]byte("id: "+ev.ID+"\n"), frame...)
					}
					if s.Raw(frame) != nil || ev.Event == "message_stop" || ev.Event == "error" || chunk["type"] == "message_stop" || chunk["type"] == "error" {
						return
					}
				} else {
					if err != nil || !json.Valid(ev.Data) || chunk["error"] != nil || ev.Event == "error" {
						upstreamError(w, s, nil, err)
						return
					}
					if chat.push(chunk, meta) {
						return
					}
				}
			}
		}
		if timer != nil {
			timer.Reset(interval)
		}
	}
}

type chatStream struct {
	writer   *sse.Writer
	model    string
	started  bool
	tokens   usage
	reason   string
	index    int
	textOpen bool
	tools    []*streamTool
	failed   bool
}

type streamTool struct {
	index    int
	id, name string
	args     []string
	started  bool
}

func (c *chatStream) emit(kind string, fields object) {
	if c.failed {
		return
	}
	fields["type"] = kind
	data, _ := json.Marshal(fields)
	c.failed = c.writer.Event(kind, data) != nil
}

func (c *chatStream) closeBlock() {
	c.emit("content_block_stop", object{"index": c.index})
	c.index++
	c.textOpen = false
}

// A finish_reason closes content, but the next choices:[] frame may carry
// the only token counts. Never finalize on the finish_reason alone.
func (c *chatStream) push(chunk object, meta core.RequestMeta) bool {
	data := obj(chunk["usage"])
	c.tokens.update(meta, data, false)
	choices := array(chunk["choices"])
	if len(choices) == 0 {
		if data != nil && c.reason != "" {
			c.finish()
			return true
		}
		return false
	}
	if !c.started {
		initial := c.tokens
		initial.output = 0
		c.emit("message_start", object{"message": message(chunk, c.model, initial)})
		c.started = true
	}
	choice := obj(choices[0])
	delta := obj(choice["delta"])
	if text := str(delta["content"]); text != "" {
		if len(c.tools) > 0 {
			c.closeTools()
		}
		if !c.textOpen {
			c.emit("content_block_start", object{"index": c.index, "content_block": object{"type": "text", "text": ""}})
			c.textOpen = true
		}
		c.emit("content_block_delta", object{"index": c.index, "delta": object{"type": "text_delta", "text": text}})
	}
	for _, v := range array(delta["tool_calls"]) {
		if c.textOpen {
			c.closeBlock()
		}
		call := obj(v)
		index := number(call["index"])
		var tool *streamTool
		for _, t := range c.tools {
			if t.index == index {
				tool = t
				break
			}
		}
		if tool == nil {
			tool = &streamTool{index: index}
			c.tools = append(c.tools, tool)
		}
		fn := obj(call["function"])
		if id := str(call["id"]); id != "" {
			tool.id = id
		}
		if name := str(fn["name"]); name != "" {
			tool.name = name
		}
		if args := str(fn["arguments"]); args != "" {
			tool.args = append(tool.args, args)
		}
		// Parallel Chat tool calls can interleave. Only emit the first one
		// immediately so Anthropic never gets a delta for a closed block.
		if tool == c.tools[0] && tool.id != "" && tool.name != "" {
			c.flushTool(tool)
		}
	}
	if reason := str(choice["finish_reason"]); reason != "" {
		c.reason = reason
		c.closeContent()
	}
	return c.failed
}

func (c *chatStream) flushTool(t *streamTool) {
	if !t.started {
		c.emit("content_block_start", object{"index": c.index, "content_block": object{"type": "tool_use", "id": t.id, "name": t.name, "input": object{}}})
		t.started = true
	}
	for _, part := range t.args {
		c.emit("content_block_delta", object{"index": c.index, "delta": object{"type": "input_json_delta", "partial_json": part}})
	}
	t.args = nil
}

func (c *chatStream) closeTools() {
	for _, t := range c.tools {
		c.flushTool(t)
		c.closeBlock()
	}
	c.tools = nil
}

func (c *chatStream) closeContent() {
	if c.textOpen {
		c.closeBlock()
	}
	c.closeTools()
}

func (c *chatStream) finish() {
	if !c.started {
		c.emit("error", object{"error": object{"type": "api_error", "message": "Empty upstream stream"}})
		return
	}
	c.closeContent()
	c.emit("message_delta", object{"delta": object{"stop_reason": stopReason(c.reason), "stop_sequence": nil}, "usage": c.tokens.anthropic()})
	c.emit("message_stop", object{})
}
