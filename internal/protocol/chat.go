// Package protocol defines the JSON shared by the hub, daemon and CLI.
package protocol

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const Version = "0.1.1"
const MaxWait = 120
const MaxBatch = 20
const MaxBody = 16384

var SessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func Label(s string) bool {
	return s != "" && utf8.RuneCountInString(s) <= 64 && strings.IndexFunc(s, unicode.IsControl) < 0
}

type Identity struct {
	Session string `json:"session"`
	Name    string `json:"name"`
	Machine string `json:"machine"`
}

func (i Identity) Valid() bool {
	return SessionID.MatchString(i.Session) && Label(i.Name) && Label(i.Machine)
}

func Short(s string) string { return s[:min(8, len(s))] }

type Request struct {
	Identity
	Ack      []int64 `json:"ack,omitempty"`
	ActiveAt int64   `json:"activeAt,omitempty"`
	AckOnly  bool    `json:"ackOnly,omitempty"`
	To       string  `json:"to,omitempty"`
	Body     string  `json:"body,omitempty"`
	Re       *int64  `json:"re,omitempty"`
}

type Agent struct {
	Identity
	Listening  bool   `json:"listening"`
	LastSeen   string `json:"lastSeen"`
	LastActive string `json:"lastActive,omitempty"`
	Queued     int    `json:"queued"`
	PendingAck int    `json:"pendingAck"`
}

type Agents struct {
	Agents []Agent `json:"agents"`
}

type Sent struct {
	ID        int64    `json:"id"`
	To        Identity `json:"to"`
	Listening bool     `json:"listening"`
	LastSeen  string   `json:"lastSeen"`
}

type Message struct {
	ID      int64   `json:"id"`
	From    *string `json:"from_session"`
	Name    *string `json:"from_name"`
	Machine *string `json:"from_machine"`
	Re      *int64  `json:"re"`
	Body    string  `json:"body"`
	Sent    string  `json:"sent_at"`
}

type Batch struct {
	Messages []Message `json:"messages"`
	More     int       `json:"more"`
}

type Receipt struct {
	ID        int64   `json:"id"`
	Status    string  `json:"status"`
	Sent      string  `json:"sentAt"`
	Delivered *string `json:"deliveredAt"`
	Resolved  *string `json:"resolvedAt"`
}

type Stream struct {
	Machine       string `json:"machine"`
	Subscriptions int    `json:"subscriptions"`
}

type Diagnostics struct {
	Release     string   `json:"release"`
	Connections []Stream `json:"connections"`
	Sent        int      `json:"sent"`
	Delayed     int      `json:"delayed"`
	Outstanding int      `json:"outstanding"`
	Oldest      *string  `json:"oldestPending"`
}

type Frame struct {
	ID     int64           `json:"id"`
	Path   string          `json:"path,omitempty"`
	Body   json.RawMessage `json:"body,omitempty"`
	Cancel bool            `json:"cancel,omitempty"`
}

type Reply struct {
	ID     int64           `json:"id"`
	Status int             `json:"status"`
	Data   json.RawMessage `json:"data"`
}

func Response(status int, data any) Reply {
	b, err := json.Marshal(data)
	if err != nil {
		return Error(500, "cannot encode response")
	}
	return Reply{Status: status, Data: b}
}

func Error(status int, message string) Reply {
	return Response(status, map[string]string{"error": message})
}
