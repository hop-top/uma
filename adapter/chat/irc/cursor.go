package irc

import (
	"encoding/json"
	"regexp"
	"time"

	"hop.top/uma/model"
)

// MaxCursorBytes is the bound a model.Ingress.ReceiverCursor has.
const MaxCursorBytes = 1024

// cursorMsgID is the shape of a message ID the cursor keeps (at most 32
// bytes); a longer or oddly shaped one is left out and the entry keeps its
// time only.
var cursorMsgID = regexp.MustCompile(`^[A-Za-z0-9_.+/=-]{1,32}$`)

// position is where the receiver stands in one configured channel: the
// message handled last and when it was sent.
type position struct {
	// ID is the message ID, "" when the message had none the cursor keeps.
	ID string
	At time.Time
}

func (p position) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{p.ID, p.At.UnixMilli()})
}

func (p *position) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil || len(raw) != 2 {
		return errBadCursor
	}
	var ms int64
	if json.Unmarshal(raw[0], &p.ID) != nil || json.Unmarshal(raw[1], &ms) != nil || ms < 0 {
		return errBadCursor
	}
	if p.ID != "" && !cursorMsgID.MatchString(p.ID) {
		return errBadCursor
	}
	p.At = time.UnixMilli(ms).UTC()
	return nil
}

var errBadCursor = final(model.Validation, "not a receiver cursor")

// cursor is the receiver cursor: the position per configured channel, keyed
// by the channel's folded name. Private queries have none: their peers are
// unbounded, and a cursor is at most MaxCursorBytes. With at most MaxChannels
// channels of at most MaxChannelNameBytes bytes and IDs of at most 32 bytes,
// the encoding stays under 900 bytes.
type cursor struct {
	V int                 `json:"v"`
	T map[string]position `json:"t"`
}

// set records that the message id sent at at was handled in channel.
func (c *cursor) set(channel, id string, at time.Time) {
	if c.T == nil {
		c.T = map[string]position{}
	}
	if !cursorMsgID.MatchString(id) {
		id = ""
	}
	c.T[channel] = position{ID: id, At: at.UTC().Truncate(time.Millisecond)}
}

// clone returns an independent copy.
func (c cursor) clone() cursor {
	out := cursor{V: 1, T: make(map[string]position, len(c.T))}
	for k, v := range c.T {
		out.T[k] = v
	}
	return out
}

// encode renders the cursor; "" for an empty one.
func (c cursor) encode() string {
	if len(c.T) == 0 {
		return ""
	}
	c.V = 1
	b, _ := json.Marshal(c) // a cursor always encodes
	return string(b)
}

// parseCursor reads a receiver cursor, keeping only the channels of keep. ok
// is false for anything that is not a cursor of this adapter.
func parseCursor(s string, keep func(channel string) bool) (cursor, bool) {
	var c cursor
	if json.Unmarshal([]byte(s), &c) != nil || c.V != 1 || len(c.T) > MaxChannels {
		return cursor{}, false
	}
	for k := range c.T {
		if !keep(k) {
			delete(c.T, k)
		}
	}
	return c, true
}
