package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func newEpicChannelCLI(command, method string, errOut io.Writer) (*flag.FlagSet, *requestCLI) {
	fs := flag.NewFlagSet("artelctl requests "+command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	reqID := new(string)
	c := &requestCLI{
		method: method,
		ids:    map[string]*string{"request": reqID},
		body:   map[string]any{},
		query:  url.Values{},
	}
	fs.StringVar(&c.endpoint, "endpoint", "http://127.0.0.1:7331", "local daemon URL (owner mode defaults to ARTEL_ENDPOINT or http://127.0.0.1:7331)")
	fs.StringVar(&c.token, "token-file", "", "private owner credential (owner mode defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	fs.StringVar(&c.agentFile, "agent-file", "", "private assignment credential (defaults to ARTEL_REQUEST_CREDENTIAL_FILE)")
	fs.StringVar(reqID, "request", "", "request identifier (defaults to assignment credential request)")
	if method == "POST" {
		fs.StringVar(&c.key, "request-id", "", "idempotency UUID for this mutation")
	}
	return fs, c
}

const epicPublishHelp = `Usage: artelctl requests epic-publish [flags]
Publish a short message to the request's epic decision channel.

Publishing is voluntary and judged by the agent (no server-side text filtering).
Publish only when another participant in the epic needs to learn or coordinate
something. Criterion: "Who will change what decision or action because of this
message?" Distinguish a proposal from an agreement.
Example agreement:
  "Merge order agreed: A merges first with the migration; B waits for A, then updates its branch and verifies compatibility."

If nothing meaningful changed, stay silent. Do not publish per-turn progress
reports, green test runs, duplicate status updates, or mandatory text
confirmations. To mark messages read without posting a text reply, advance the
read cursor explicitly with "artelctl requests epic-ack --through-seq <SEQ>".`

func runRequestEpicPublish(args []string, out, errOut io.Writer) int {
	fs, c := newEpicChannelCLI("epic-publish", "POST", errOut)
	fs.SetOutput(io.Discard)
	var text string
	fs.StringVar(&text, "text", "", "short decision text for the request's epic channel")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, epicPublishHelp)
		_, _ = fmt.Fprintln(w)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return resultFail(errOut, "requests", 2, "invalid options")
	}
	if err := c.validateOptions("epic-publish", fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	if !validResultArgumentText(text, domain.EpicChannelMaxTextBytes, true) {
		return resultFail(errOut, "requests", 2, "valid --text required")
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	reqID := *c.ids["request"]
	if !validCanonicalID(reqID) {
		return resultFail(errOut, "requests", 2, "invalid request identifier")
	}
	key, err := resultKey(c.key)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	var data json.RawMessage
	err = client.request("POST", "/acp/v1/requests/"+reqID+"/epic-channel", key, store.PublishEpicChannelInput{Text: text}, &data)
	if err != nil {
		var status resultHTTPStatus
		if errors.As(err, &status) {
			return resultFail(errOut, "requests", 1, fmt.Sprintf("API rejected operation (HTTP %d)", status))
		}
		return resultFail(errOut, "requests", 1, err.Error())
	}
	var msg domain.EpicChannelMessage
	if err := json.Unmarshal(data, &msg); err != nil || !validCanonicalID(msg.ID) || msg.Seq < 1 {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(data)), msg.ID, key)
}

const epicChannelHelp = `Usage: artelctl requests epic-channel [flags]
By default, read a page of unread messages from the request's epic decision
channel, after your saved read position. Use --history to start at the beginning
and include messages you have already acknowledged.

In either mode, pass a nonzero next_after from the response as --after on the
next call, keeping the same mode. A next_after of 0 means there are no more pages.

Reading does not advance your saved position. To mark all messages through
<SEQ> as read, including any you skipped, run
  artelctl requests epic-ack --through-seq <SEQ>
Use the last sequence number you processed without gaps. If interrupted,
restart without --after before acknowledging.`

func runRequestEpicChannel(args []string, out, errOut io.Writer) int {
	fs, c := newEpicChannelCLI("epic-channel", "GET", errOut)
	fs.SetOutput(io.Discard)
	var history bool
	var afterStr, limitStr string
	fs.BoolVar(&history, "history", false, "read full epic channel history ignoring stored read cursor")
	fs.StringVar(&afterStr, "after", "", "return messages with seq strictly greater than after")
	fs.StringVar(&limitStr, "limit", "", "maximum number of messages per page (1..50)")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), epicChannelHelp)
		_, _ = fmt.Fprintln(fs.Output())
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return resultFail(errOut, "requests", 2, "invalid options")
	}
	if err := c.validateOptions("epic-channel", fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	if history {
		c.query.Set("mode", domain.EpicChannelModeHistory)
	}
	if afterStr != "" {
		v, err := strconv.ParseInt(afterStr, 10, 64)
		if err != nil || v < 0 {
			return resultFail(errOut, "requests", 2, "non-negative --after required")
		}
		c.query.Set("after", strconv.FormatInt(v, 10))
	}
	if limitStr != "" {
		v, err := strconv.Atoi(limitStr)
		if err != nil || v < 1 || v > 50 {
			return resultFail(errOut, "requests", 2, "limit between 1 and 50 required")
		}
		c.query.Set("limit", strconv.Itoa(v))
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	reqID := *c.ids["request"]
	if !validCanonicalID(reqID) {
		return resultFail(errOut, "requests", 2, "invalid request identifier")
	}
	path := "/acp/v1/requests/" + reqID + "/epic-channel"
	if len(c.query) > 0 {
		path += "?" + c.query.Encode()
	}
	var data json.RawMessage
	if err := client.request("GET", path, "", nil, &data); err != nil {
		var status resultHTTPStatus
		if errors.As(err, &status) {
			return resultFail(errOut, "requests", 1, fmt.Sprintf("API rejected operation (HTTP %d)", status))
		}
		return resultFail(errOut, "requests", 1, err.Error())
	}
	return printOutput(out, strings.TrimSpace(string(data)))
}

func runRequestEpicAck(args []string, out, errOut io.Writer) int {
	fs, c := newEpicChannelCLI("epic-ack", "POST", errOut)
	var throughSeqStr string
	fs.StringVar(&throughSeqStr, "through-seq", "", "highest received epic channel seq to acknowledge (required, >= 1)")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return 2
	}
	if err := c.validateOptions("epic-ack", fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	throughSeq, err := strconv.ParseInt(throughSeqStr, 10, 64)
	if err != nil || throughSeq < 1 {
		return resultFail(errOut, "requests", 2, "positive --through-seq required")
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	reqID := *c.ids["request"]
	if !validCanonicalID(reqID) {
		return resultFail(errOut, "requests", 2, "invalid request identifier")
	}
	key, err := resultKey(c.key)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	var data json.RawMessage
	err = client.request("POST", "/acp/v1/requests/"+reqID+"/epic-channel/ack", key, store.AckEpicChannelInput{ThroughSeq: throughSeq}, &data)
	if err != nil {
		var status resultHTTPStatus
		if errors.As(err, &status) {
			return resultFail(errOut, "requests", 1, fmt.Sprintf("API rejected operation (HTTP %d)", status))
		}
		return resultFail(errOut, "requests", 1, err.Error())
	}
	var cursor domain.EpicChannelCursor
	if err := json.Unmarshal(data, &cursor); err != nil || !validCanonicalID(cursor.RequestID) || cursor.Participant == "" || cursor.LastReadSeq < throughSeq {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(data)), cursor.RequestID, key)
}
