// ABOUTME: Bounded, revision-bound reads of tool evidence attached to a message.
package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/signals"
)

type toolEvidenceIn struct {
	SessionID        string `json:"session_id" jsonschema:"Full stored session ID."`
	Ordinal          int    `json:"ordinal" jsonschema:"Message ordinal from search_content."`
	ExpectedRevision string `json:"expected_revision,omitempty" jsonschema:"Revision from search or a previous read."`
	CallIndex        *int   `json:"call_index,omitempty" jsonschema:"Index from the call listing; omit to list calls."`
	EventIndex       *int   `json:"event_index,omitempty" jsonschema:"Optional chronological result event index."`
	Kind             string `json:"kind,omitempty" jsonschema:"input or result; required with call_index."`
	Limit            int    `json:"limit,omitempty" jsonschema:"Calls per listing page, default 20, maximum 100."`
	MaxChars         int    `json:"max_chars,omitempty" jsonschema:"Characters per content page, default 2000, maximum 20000."`
	Cursor           string `json:"cursor,omitempty" jsonschema:"Opaque continuation from the previous page."`
}

type evidenceCall struct {
	Index      int    `json:"call_index"`
	ToolName   string `json:"tool_name"`
	Category   string `json:"category"`
	ToolUseID  string `json:"tool_use_id,omitempty"`
	EventCount int    `json:"event_count"`
}
type toolEvidenceOut struct {
	TranscriptRevision string         `json:"transcript_revision"`
	Calls              []evidenceCall `json:"calls"`
	Availability       string         `json:"availability,omitempty"`
	Content            *string        `json:"content,omitempty"`
	NextCursor         string         `json:"next_cursor,omitempty"`
}
type evidenceCursor struct {
	Version    int    `json:"v"`
	Source     string `json:"s"`
	Session    string `json:"i"`
	Revision   string `json:"r"`
	Ordinal    int    `json:"o"`
	CallIndex  *int   `json:"c,omitempty"`
	EventIndex *int   `json:"e,omitempty"`
	Kind       string `json:"k,omitempty"`
	Offset     int    `json:"p"`
}

func (t *toolset) toolEvidence(ctx context.Context, _ *mcp.CallToolRequest, in toolEvidenceIn) (*mcp.CallToolResult, toolEvidenceOut, error) {
	if in.SessionID == "" || in.Ordinal < 0 || (in.CallIndex == nil && in.Kind != "") ||
		(in.CallIndex != nil && (*in.CallIndex < 0 || (in.Kind != "input" && in.Kind != "result"))) || (in.EventIndex != nil && (*in.EventIndex < 0 || in.CallIndex == nil || in.Kind != "result")) {
		return nil, toolEvidenceOut{}, errors.New("invalid tool evidence request")
	}
	c := evidenceCursor{Version: 1, Session: in.SessionID, Revision: in.ExpectedRevision, Ordinal: in.Ordinal, CallIndex: in.CallIndex, EventIndex: in.EventIndex, Kind: in.Kind}
	if in.Cursor != "" {
		c = evidenceCursor{}
		raw, err := base64.RawURLEncoding.DecodeString(in.Cursor)
		if err != nil || json.Unmarshal(raw, &c) != nil || c.Version != 1 || c.Source == "" || c.Revision == "" || c.Offset <= 0 {
			return nil, toolEvidenceOut{}, errors.New("invalid cursor")
		}
		if c.Session != in.SessionID || c.Ordinal != in.Ordinal || c.Kind != in.Kind ||
			(c.CallIndex == nil) != (in.CallIndex == nil) || (c.CallIndex != nil && *c.CallIndex != *in.CallIndex) ||
			(c.EventIndex == nil) != (in.EventIndex == nil) || (c.EventIndex != nil && *c.EventIndex != *in.EventIndex) ||
			(in.ExpectedRevision != "" && in.ExpectedRevision != c.Revision) {
			return nil, toolEvidenceOut{}, fmt.Errorf("%w: cursor does not match request", service.ErrSourceChanged)
		}
	}
	zero := 0
	res, err := t.svc.Messages(ctx, in.SessionID, service.MessageFilter{Around: &in.Ordinal, Before: &zero, After: &zero, ExpectedRevision: c.Revision, EvidenceSource: c.Source})
	if err != nil {
		return nil, toolEvidenceOut{}, err
	}
	if len(res.Messages) != 1 || res.Messages[0].Ordinal != in.Ordinal || isSystemMessage(res.Messages[0]) {
		return nil, toolEvidenceOut{}, fmt.Errorf("%w: cited message is not available", service.ErrSourceChanged)
	}
	if res.EvidenceSource == "" || res.TranscriptRevision == "" {
		return nil, toolEvidenceOut{}, errors.New("tool evidence requires revision-bound source")
	}
	if (c.Source != "" && c.Source != res.EvidenceSource) || (c.Revision != "" && c.Revision != res.TranscriptRevision) {
		return nil, toolEvidenceOut{}, fmt.Errorf("%w: requested source or revision changed", service.ErrSourceChanged)
	}
	{
		check, err := t.svc.Messages(ctx, in.SessionID, service.MessageFilter{Around: &in.Ordinal, Before: &zero, After: &zero, ExpectedRevision: res.TranscriptRevision, EvidenceSource: res.EvidenceSource})
		if err != nil {
			return nil, toolEvidenceOut{}, err
		}
		if check.TranscriptRevision != res.TranscriptRevision || check.EvidenceSource != res.EvidenceSource {
			return nil, toolEvidenceOut{}, fmt.Errorf("%w: source changed during read", service.ErrSourceChanged)
		}
	}
	c.Source, c.Revision = res.EvidenceSource, res.TranscriptRevision
	out := toolEvidenceOut{TranscriptRevision: c.Revision}
	calls := res.Messages[0].ToolCalls
	if in.CallIndex == nil {
		if c.Offset > len(calls) {
			return nil, out, errors.New("invalid cursor offset")
		}
		end := min(c.Offset+clampLimit(in.Limit, 20, 100), len(calls))
		out.Calls = make([]evidenceCall, 0, end-c.Offset)
		for i := c.Offset; i < end; i++ {
			out.Calls = append(out.Calls, evidenceCall{Index: i, ToolName: secrets.Redact(calls[i].ToolName), Category: secrets.Redact(calls[i].Category), ToolUseID: secrets.Redact(calls[i].ToolUseID), EventCount: len(calls[i].ResultEvents)})
		}
		if end < len(calls) {
			c.Offset = end
			out.NextCursor = encodeEvidenceCursor(c)
		}
		return nil, out, nil
	}
	if *in.CallIndex >= len(calls) {
		return nil, out, errors.New("call_index not found")
	}
	tc := calls[*in.CallIndex]
	var content string
	if in.Kind == "input" {
		if tc.InputJSON == "" {
			out.Availability = "missing"
			return nil, out, nil
		}
		var partial bool
		content, partial = redactToolInput(tc.InputJSON, len([]rune(tc.InputJSON))+1)
		if partial {
			return nil, out, errors.New("tool input could not be fully redacted")
		}
		out.Availability = "available"
	} else if in.EventIndex != nil {
		if *in.EventIndex >= len(tc.ResultEvents) {
			return nil, out, errors.New("event_index not found")
		}
		ev := tc.ResultEvents[*in.EventIndex]
		content = ev.Content
		out.Availability = "available"
		if signals.IsUnknownResultContent(content) || (content == "" && ev.ContentLength > 0) {
			out.Availability = "unknown"
		}
	} else {
		content, out.Availability = evidenceResult(tc)
	}
	if out.Availability != "available" {
		return nil, out, nil
	}
	if in.Kind == "result" && content != "" {
		var partial bool
		content, partial = redactToolInput(content, len([]rune(content))+1)
		if partial {
			return nil, out, errors.New("tool result could not be fully redacted")
		}
	}
	runes := []rune(content)
	if c.Offset > len(runes) || (in.Cursor != "" && c.Offset == len(runes)) {
		return nil, out, errors.New("invalid cursor offset")
	}
	end := min(c.Offset+clampLimit(in.MaxChars, 2000, 20000), len(runes))
	chunk := string(runes[c.Offset:end])
	out.Content = &chunk
	if end < len(runes) {
		c.Offset = end
		out.NextCursor = encodeEvidenceCursor(c)
	}
	return nil, out, nil
}

func encodeEvidenceCursor(c evidenceCursor) string {
	if c.Source == "" || c.Revision == "" {
		return ""
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func evidenceResult(tc db.ToolCall) (string, string) {
	content := tc.ResultContent
	if content == "" && len(tc.ResultEvents) > 0 {
		content = db.SummarizeToolResultEvents(tc.ResultEvents)
	}
	events := make([]signals.ResultContentEvidence, 0, len(tc.ResultEvents))
	for _, ev := range tc.ResultEvents {
		events = append(events, signals.ResultContentEvidence{AgentID: ev.AgentID, Content: ev.Content})
	}
	if signals.ToolResultContentUnknown(content, len(events), events) {
		return "", "unknown"
	}
	if content != "" {
		return content, "available"
	}
	if tc.ResultContentLength > 0 {
		return "", "unknown"
	}
	if len(tc.ResultEvents) > 0 {
		return "", "available"
	}
	return "", "missing"
}
