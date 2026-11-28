package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func TestToolEvidenceProtocol(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "evidence", "proj")
	secret := "AKIA7QHWN2DKR4FYPLJM"
	dbtest.SeedMessages(t, d, toolCallMsg("evidence", 0,
		db.ToolCall{ToolName: "one", InputJSON: `{"value":"` + secret + `"}`, ResultContent: "alpha " + secret + " 日本語"},
		db.ToolCall{ToolName: "two", ResultContentLength: 12},
	))
	srv := newServer(ServeOptions{Service: service.NewDirectBackend(d, nil), Profile: ProfileMemory})
	ss, cs := newInMemoryPair(t, srv)
	defer func() { require.NoError(t, cs.Close()); require.NoError(t, ss.Wait()) }()
	call := func(args map[string]any) toolEvidenceOut {
		res, err := cs.CallTool(t.Context(), callParams(ToolGetToolEvidence, args))
		require.NoError(t, err)
		return decodeStructured[toolEvidenceOut](t, res)
	}
	first := call(map[string]any{"session_id": "evidence", "ordinal": 0, "limit": 1})
	require.Len(t, first.Calls, 1)
	require.NotEmpty(t, first.NextCursor)
	second := call(map[string]any{"session_id": "evidence", "ordinal": 0, "limit": 1, "cursor": first.NextCursor})
	require.Len(t, second.Calls, 1)
	assert.Equal(t, 1, second.Calls[0].Index)
	args := map[string]any{"session_id": "evidence", "ordinal": 0, "call_index": 0, "kind": "result", "max_chars": 3}
	var content strings.Builder
	for {
		page := call(args)
		assert.Equal(t, "available", page.Availability)
		require.NotNil(t, page.Content)
		content.WriteString(*page.Content)
		if page.NextCursor == "" {
			break
		}
		args["cursor"] = page.NextCursor
	}
	assert.NotContains(t, content.String(), secret)
	assert.Contains(t, content.String(), "日本語")
	unknown := call(map[string]any{"session_id": "evidence", "ordinal": 0, "call_index": 1, "kind": "result"})
	assert.Equal(t, "unknown", unknown.Availability)
	input := call(map[string]any{"session_id": "evidence", "ordinal": 0, "call_index": 0, "kind": "input"})
	require.NotNil(t, input.Content)
	assert.NotContains(t, *input.Content, secret)
}

type changingEvidenceService struct {
	service.SessionService
	reads   int
	message db.Message
	unbound bool
	ignore  bool
}

func (s *changingEvidenceService) Messages(_ context.Context, _ string, f service.MessageFilter) (*service.MessageList, error) {
	s.reads++
	if (f.ExpectedRevision != "" || f.EvidenceSource != "") && !s.ignore {
		return nil, fmt.Errorf("%w: changed", service.ErrSourceChanged)
	}
	result := &service.MessageList{Messages: []db.Message{s.message}}
	if !s.unbound {
		result.TranscriptRevision = "rev"
		result.EvidenceSource = "source"
		if s.ignore && s.reads > 1 {
			result.TranscriptRevision = "changed"
		}
	}
	return result, nil
}

func TestToolEvidenceRejectsIgnoredBinding(t *testing.T) {
	svc := &changingEvidenceService{message: toolCallMsg("s", 0, db.ToolCall{ToolName: "call"}), ignore: true}
	_, _, err := (&toolset{svc: svc}).toolEvidence(t.Context(), nil, toolEvidenceIn{SessionID: "s"})
	require.ErrorIs(t, err, service.ErrSourceChanged)
}

func TestToolEvidenceRejectsChangedOrUnboundSource(t *testing.T) {
	for _, unbound := range []bool{false, true} {
		svc := &changingEvidenceService{message: toolCallMsg("s", 0, db.ToolCall{ToolName: "call"}), unbound: unbound}
		_, _, err := (&toolset{svc: svc}).toolEvidence(t.Context(), nil, toolEvidenceIn{SessionID: "s"})
		require.Error(t, err)
		if !unbound {
			require.ErrorIs(t, err, service.ErrSourceChanged)
			assert.Equal(t, 2, svc.reads)
		}
	}
}

func TestToolEvidenceRejectsMismatchedCursorsAndSystem(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s", "proj")
	message := toolCallMsg("s", 0, db.ToolCall{ToolName: "one", ResultContent: "abcdef"}, db.ToolCall{ToolName: "two"})
	hidden := toolCallMsg("s", 1, db.ToolCall{ToolName: "hidden", ResultContent: "secret"})
	hidden.IsSystem = true
	dbtest.SeedMessages(t, d, message, hidden)
	index := 0
	in := toolEvidenceIn{SessionID: "s", CallIndex: &index, Kind: "result", MaxChars: 2}
	_, page, err := ts.toolEvidence(t.Context(), nil, in)
	require.NoError(t, err)
	require.NotEmpty(t, page.NextCursor)
	in.Cursor = page.NextCursor
	in.SessionID = "other"
	_, _, err = ts.toolEvidence(t.Context(), nil, in)
	require.ErrorIs(t, err, service.ErrSourceChanged)
	in.SessionID = "s"
	other := 1
	in.CallIndex = &other
	_, _, err = ts.toolEvidence(t.Context(), nil, in)
	require.ErrorIs(t, err, service.ErrSourceChanged)
	in.CallIndex = &index
	in.EventIndex = &other
	_, _, err = ts.toolEvidence(t.Context(), nil, in)
	require.ErrorIs(t, err, service.ErrSourceChanged)
	in.EventIndex = nil
	cursor := evidenceCursor{Version: 1, Source: "wrong", Session: "s", Revision: page.TranscriptRevision, Ordinal: 0, CallIndex: &index, Kind: "result", Offset: 2}
	in.Cursor = encodeEvidenceCursor(cursor)
	_, _, err = ts.toolEvidence(t.Context(), nil, in)
	require.ErrorIs(t, err, service.ErrSourceChanged)
	in.Cursor = "not a cursor"
	_, _, err = ts.toolEvidence(t.Context(), nil, in)
	require.Error(t, err)
	in = toolEvidenceIn{SessionID: "s", Ordinal: 1}
	_, _, err = ts.toolEvidence(t.Context(), nil, in)
	require.ErrorIs(t, err, service.ErrSourceChanged)
	in = toolEvidenceIn{SessionID: "s", ExpectedRevision: "stale"}
	_, _, err = ts.toolEvidence(t.Context(), nil, in)
	require.ErrorIs(t, err, service.ErrSourceChanged)
}

func TestToolEvidenceEventSelection(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "events", "proj")
	dbtest.SeedMessages(t, d, toolCallMsg("events", 0, db.ToolCall{ToolName: "call", ResultEvents: []db.ToolResultEvent{{Content: "earlier", Source: "tool"}, {Content: "later", Source: "tool"}}}))
	_, listing, err := ts.toolEvidence(t.Context(), nil, toolEvidenceIn{SessionID: "events"})
	require.NoError(t, err)
	require.Len(t, listing.Calls, 1)
	require.Equal(t, 2, listing.Calls[0].EventCount)
	index, event := 0, 0
	_, result, err := ts.toolEvidence(t.Context(), nil, toolEvidenceIn{SessionID: "events", CallIndex: &index, EventIndex: &event, Kind: "result"})
	require.NoError(t, err)
	require.NotNil(t, result.Content)
	assert.Equal(t, "earlier", *result.Content)
}

func TestEvidenceResultAvailability(t *testing.T) {
	for _, tc := range []struct {
		call db.ToolCall
		want string
	}{
		{db.ToolCall{}, "missing"},
		{db.ToolCall{ResultContentLength: 3}, "unknown"},
		{db.ToolCall{ResultContent: "[image]"}, "unknown"},
		{db.ToolCall{ResultEvents: []db.ToolResultEvent{{Status: "success"}}}, "available"},
	} {
		_, got := evidenceResult(tc.call)
		assert.Equal(t, tc.want, got)
	}
}
