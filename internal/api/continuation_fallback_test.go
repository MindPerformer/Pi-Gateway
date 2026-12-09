package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"pi-gateway/internal/store"
)

// Each received create has distinct output and usage, so a successful full
// replay cannot accidentally retain the rejected attempt's ID or baseline.
type fallbackGatewayBackend struct {
	connections atomic.Int64
	requests    atomic.Int64
	httpCalls   atomic.Int64
	turns       chan gatewayTurn
	rejections  map[int64][]map[string]any
}

func newFallbackGatewayBackend(rejections map[int64][]map[string]any) *fallbackGatewayBackend {
	return &fallbackGatewayBackend{turns: make(chan gatewayTurn, 16), rejections: rejections}
}

func (b *fallbackGatewayBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		b.httpCalls.Add(1)
		http.Error(w, "unexpected HTTP generation", http.StatusBadGateway)
		return
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	connection := b.connections.Add(1)
	for {
		var body map[string]any
		if err := conn.ReadJSON(&body); err != nil {
			return
		}
		if !acceptWSCreate(conn, body) || !b.respond(conn, connection, r.Header, body) {
			return
		}
	}
}

func (b *fallbackGatewayBackend) respond(conn *websocket.Conn, connection int64, headers http.Header, body map[string]any) bool {
	attempt := b.requests.Add(1)
	id := fmt.Sprintf("fallback-response-%d", attempt)
	b.turns <- gatewayTurn{connection: connection, id: id, headers: headers.Clone(), body: body}
	events, rejected := b.rejections[attempt]
	if !rejected {
		events = []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": id}},
			{"type": "response.completed", "response": map[string]any{
				"id": id, "status": "completed", "output": fallbackGatewayOutput(attempt),
				"usage": map[string]any{"input_tokens": 100 * attempt, "output_tokens": 10 * attempt, "total_tokens": 110 * attempt},
			}},
		}
	}
	for _, event := range events {
		if err := conn.WriteJSON(event); err != nil {
			return false
		}
	}
	return true
}

func fallbackGatewayOutput(attempt int64) []any {
	if attempt == 1 {
		return []any{map[string]any{
			"type": "function_call", "id": "fc_fallback", "status": "completed",
			"call_id": "call_fallback", "name": "lookup", "arguments": `{"key":"sample"}`,
		}}
	}
	return []any{map[string]any{
		"type": "message", "id": fmt.Sprintf("msg_fallback_%d", attempt), "status": "completed", "role": "assistant",
		"content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("answer %d", attempt)}},
	}}
}

func fallbackGatewayRejection(code string) map[string]any {
	problem := map[string]any{"type": "invalid_request_error", "code": code, "message": "Previous response was not found."}
	if code == "invalid_request_error" {
		problem["message"] = "No tool call found for function call output with call_id call_fallback."
	}
	return map[string]any{"type": "error", "error": problem}
}

func fallbackGatewayCreate(input []any) map[string]any {
	body := gatewayCreate(input, "", "")
	body["model"] = "gpt-5.5"
	body["instructions"] = "Use the supplied tool history."
	body["tools"] = []any{map[string]any{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}}}
	return body
}

func fallbackGatewayNextInput(firstInput []any) ([]any, []any) {
	delta := []any{
		map[string]any{"type": "function_call_output", "call_id": "call_fallback", "output": "sample result"},
		gatewayUser("continue"),
	}
	full := append(append(slices.Clone(firstInput), fallbackGatewayOutput(1)...), delta...)
	return full, delta
}

type fallbackGatewayReply struct {
	status   int
	events   []map[string]any
	terminal map[string]any
}

func newFallbackGatewayExchange(t *testing.T, h *testHarness, ingress string) func(map[string]any) fallbackGatewayReply {
	t.Helper()
	if ingress == "websocket" {
		conn := dialGatewayContinuation(t, h, h.key)
		return func(body map[string]any) fallbackGatewayReply {
			return fallbackGatewayWSReply(t, conn, body)
		}
	}
	requestNumber := 0
	return func(body map[string]any) fallbackGatewayReply {
		requestNumber++
		body["stream"] = ingress == "http-sse"
		headers := http.Header{"Session_id": []string{"fallback-conversation"}, "X-Client-Request-Id": []string{fmt.Sprintf("fallback-%d", requestNumber)}}
		status, payload := gatewayHTTP(t, h, body, headers)
		return fallbackGatewayHTTPReply(t, status, payload)
	}
}

func fallbackGatewayWSReply(t *testing.T, conn *websocket.Conn, body map[string]any) fallbackGatewayReply {
	t.Helper()
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := conn.WriteJSON(body); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var reply fallbackGatewayReply
	for {
		var event map[string]any
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("receive fallback turn: %v", err)
		}
		reply.events = append(reply.events, event)
		if fallbackGatewayTerminal(event) {
			reply.terminal = event
			return reply
		}
	}
}

func fallbackGatewayHTTPReply(t *testing.T, status int, payload []byte) fallbackGatewayReply {
	t.Helper()
	reply := fallbackGatewayReply{status: status}
	if json.Valid(payload) {
		var body map[string]any
		if err := json.Unmarshal(payload, &body); err != nil {
			t.Fatal(err)
		}
		reply.terminal = body
		if body["id"] != nil {
			reply.terminal = map[string]any{"type": "response.completed", "response": body}
		}
		return reply
	}
	for _, raw := range unifiedSSEEvents(t, payload) {
		var event map[string]any
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		reply.events = append(reply.events, event)
		reply.terminal = event
	}
	return reply
}

func fallbackGatewayTerminal(event map[string]any) bool {
	switch event["type"] {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "error":
		return true
	default:
		return false
	}
}

func fallbackGatewaySuccess(t *testing.T, reply fallbackGatewayReply) string {
	t.Helper()
	if reply.status != 0 && reply.status != http.StatusOK {
		t.Fatalf("fallback HTTP status = %d: %v", reply.status, reply.terminal)
	}
	id := gatewayResponseID(t, reply.terminal)
	if reply.events != nil {
		assertFallbackGatewayEventTypes(t, reply.events, []string{"response.created", "response.completed"})
		for _, event := range reply.events {
			response, _ := event["response"].(map[string]any)
			if response["id"] != id {
				t.Fatalf("client saw an event from the rejected attempt: %v", event)
			}
		}
	}
	return id
}

func assertFallbackGatewayEventTypes(t *testing.T, events []map[string]any, want []string) {
	t.Helper()
	var types []string
	for _, event := range events {
		typ, _ := event["type"].(string)
		types = append(types, typ)
	}
	if !reflect.DeepEqual(types, want) {
		t.Fatalf("client event types = %v, want %v", types, want)
	}
}

func fallbackGatewayObservedTurn(t *testing.T, b *fallbackGatewayBackend) gatewayTurn {
	t.Helper()
	select {
	case turn := <-b.turns:
		assertWSCreateTransportFields(t, turn.body)
		return turn
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not receive a fallback attempt")
		return gatewayTurn{}
	}
}

func TestGatewayContinuationFullFallbackRebuildsBaseline(t *testing.T) {
	for _, ingress := range []string{"http-sse", "http-json", "websocket"} {
		for _, code := range []string{"previous_response_not_found", "invalid_request_error"} {
			t.Run(ingress+"/"+code, func(t *testing.T) {
				testGatewayContinuationFullFallback(t, ingress, code)
			})
		}
	}
}

func testGatewayContinuationFullFallback(t *testing.T, ingress, code string) {
	t.Helper()
	b := newFallbackGatewayBackend(map[int64][]map[string]any{2: {fallbackGatewayRejection(code)}})
	h := newHarness(t, b, "websocket-cached")
	t.Cleanup(h.dataPlane.Close)
	exchange := newFallbackGatewayExchange(t, h, ingress)
	firstInput := []any{gatewayUser("start")}
	firstID := fallbackGatewaySuccess(t, exchange(fallbackGatewayCreate(firstInput)))
	firstTurn := fallbackGatewayObservedTurn(t, b)

	fullInput, delta := fallbackGatewayNextInput(firstInput)
	second := fallbackGatewayCreate(fullInput)
	second["previous_response_id"] = nil
	second["client_metadata"] = map[string]any{"root_turn_id": "fallback-second"}
	recoveredID := fallbackGatewaySuccess(t, exchange(second))
	deltaTurn := fallbackGatewayObservedTurn(t, b)
	fullTurn := fallbackGatewayObservedTurn(t, b)
	assertFallbackGatewayRecoveryWire(t, firstTurn, deltaTurn, fullTurn, firstID, recoveredID, fullInput, delta)

	thirdDelta := []any{gatewayUser("third turn")}
	thirdInput := append(append(slices.Clone(fullInput), fallbackGatewayOutput(3)...), thirdDelta...)
	third := fallbackGatewayCreate(thirdInput)
	third["client_metadata"] = map[string]any{"root_turn_id": "fallback-third"}
	fallbackGatewaySuccess(t, exchange(third))
	thirdTurn := fallbackGatewayObservedTurn(t, b)
	assertFallbackGatewayThirdTurn(t, fullTurn, thirdTurn, recoveredID, thirdDelta)

	// Wait for normal HTTP handlers and hijacked WS handlers, including budget
	// settlement after the usage row, before asserting durable request counts.
	finishFallbackGateway(t, h, 3)
	assertFallbackGatewayCounts(t, b, 4, 2)
	assertFallbackGatewaySuccessLedger(t, h)
	assertFallbackGatewayRecoveryCapture(t, h, recoveredID, code)
}

func assertFallbackGatewayRecoveryWire(t *testing.T, first, delta, full gatewayTurn, firstID, recoveredID string, fullInput, deltaInput []any) {
	t.Helper()
	if delta.connection != first.connection || delta.body["previous_response_id"] != firstID || !reflect.DeepEqual(delta.body["input"], deltaInput) {
		t.Fatalf("second turn was not the expected implicit delta: %v", delta)
	}
	if full.connection == delta.connection || full.body["previous_response_id"] != nil || !reflect.DeepEqual(full.body["input"], fullInput) {
		t.Fatalf("retry did not send complete tool history without a parent on a fresh socket: %v", full)
	}
	if recoveredID != full.id || recoveredID == firstID || recoveredID == delta.id {
		t.Fatalf("successful replay ID = %s, first/rejected/replay = %s/%s/%s", recoveredID, firstID, delta.id, full.id)
	}
	assertFallbackGatewayReplayIdentity(t, delta, full)
}

func assertFallbackGatewayReplayIdentity(t *testing.T, delta, full gatewayTurn) {
	t.Helper()
	for _, name := range []string{"model", "instructions", "tools", "client_metadata"} {
		if !reflect.DeepEqual(full.body[name], delta.body[name]) {
			t.Errorf("full replay changed %s: %v -> %v", name, delta.body[name], full.body[name])
		}
	}
	for _, name := range []string{"Authorization", "Chatgpt-Account-Id", "Session-Id"} {
		if full.headers.Get(name) != delta.headers.Get(name) {
			t.Errorf("full replay changed %s", name)
		}
	}
}

func assertFallbackGatewayThirdTurn(t *testing.T, full, third gatewayTurn, recoveredID string, delta []any) {
	t.Helper()
	if third.connection != full.connection || third.body["previous_response_id"] != recoveredID || !reflect.DeepEqual(third.body["input"], delta) {
		t.Fatalf("third turn did not use the successful full replay's complete baseline: %v", third)
	}
}

func assertFallbackGatewayCounts(t *testing.T, b *fallbackGatewayBackend, requests, connections int64) {
	t.Helper()
	if b.requests.Load() != requests || b.connections.Load() != connections || b.httpCalls.Load() != 0 {
		t.Fatalf("requests/connections/HTTP calls = %d/%d/%d, want %d/%d/0", b.requests.Load(), b.connections.Load(), b.httpCalls.Load(), requests, connections)
	}
}

func fallbackGatewayUsageRows(t *testing.T, h *testHarness, want int64) []store.UsageRecord {
	t.Helper()
	rows, total, err := h.store.ListUsageRecords(t.Context(), store.UsageFilter{Limit: 10})
	if err != nil || total != want || int64(len(rows)) != want {
		t.Fatalf("logical request ledger: total=%d rows=%d want=%d err=%v", total, len(rows), want, err)
	}
	return rows
}

func finishFallbackGateway(t *testing.T, h *testHarness, want int64) {
	t.Helper()
	// Reading a terminal event does not imply the server has finished that
	// turn. Avoid turning its original error into cancellation during cleanup.
	gatewayAwait(t, func() bool {
		rows, total, err := h.store.ListUsageRecords(t.Context(), store.UsageFilter{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if total < want {
			return false
		}
		for _, row := range rows {
			if row.Outcome == "running" {
				return false
			}
		}
		return true
	}, "gateway did not finalize all logical requests")
	h.dataPlane.Close()
	h.server.Close()
}

func assertFallbackGatewaySuccessLedger(t *testing.T, h *testHarness) {
	t.Helper()
	rows := fallbackGatewayUsageRows(t, h, 3)
	var totals []int64
	var cost int64
	for _, row := range rows {
		if row.Outcome != "succeeded" || row.AccountID != h.accountID || row.UpstreamTransport != "websocket" {
			t.Fatalf("internal rejection leaked into the logical request outcome: %+v", row)
		}
		assertFallbackGatewayUsage(t, row)
		// StatusCode records the upstream handshake. The full retry must keep
		// its successful 101; the third turn reuses a socket without a handshake.
		if *row.TotalTokens != 440 && row.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("fresh successful attempt status = %d, want 101", row.StatusCode)
		}
		totals = append(totals, *row.TotalTokens)
		cost += *row.CostMicros
	}
	slices.Sort(totals)
	if !reflect.DeepEqual(totals, []int64{110, 330, 440}) {
		t.Fatalf("usage includes a rejected attempt or duplicates final counters: %v", totals)
	}
	assertFallbackGatewayCharges(t, h, 3, cost)
}

func assertFallbackGatewayUsage(t *testing.T, row store.UsageRecord) {
	t.Helper()
	if row.InputTokens == nil || row.OutputTokens == nil || row.TotalTokens == nil || row.CostMicros == nil {
		t.Fatalf("successful fallback lost reported usage or pricing: %+v", row)
	}
	if *row.CostMicros <= 0 || *row.InputTokens+*row.OutputTokens != *row.TotalTokens || *row.InputTokens != 10**row.OutputTokens {
		t.Fatalf("reported usage changed during fallback: %+v", row)
	}
}

func assertFallbackGatewayCharges(t *testing.T, h *testHarness, wantCount int, wantCost int64) {
	t.Helper()
	var count int
	var cost int64
	err := h.store.QueryRowContext(t.Context(), `SELECT count(*),coalesce(sum(cost_micros),0) FROM key_charge_events`).Scan(&count, &cost)
	if err != nil || count != wantCount || cost != wantCost {
		t.Fatalf("settlements = %d/%d, want %d/%d: %v", count, cost, wantCount, wantCost, err)
	}
}

func assertFallbackGatewayRecoveryCapture(t *testing.T, h *testHarness, recoveredID, code string) {
	t.Helper()
	captures, total, err := h.store.ListCaptures(t.Context(), store.CaptureFilter{Limit: 10, IncludePayloads: true})
	if err != nil || total != 3 || len(captures) != 3 {
		t.Fatalf("fallback capture count = %d/%d: %v", total, len(captures), err)
	}
	for _, record := range captures {
		if record.ResponseID == recoveredID {
			assertFallbackGatewayCaptureFrames(t, record, code)
			return
		}
	}
	t.Fatal("successful full replay has no capture")
}

func assertFallbackGatewayCaptureFrames(t *testing.T, record *store.Capture, code string) {
	t.Helper()
	if record.Outcome != store.OutcomeOK || record.Status != http.StatusSwitchingProtocols || record.TotalTokens != 330 {
		t.Fatalf("recovered capture outcome/usage = %s/%d/%d", record.Outcome, record.Status, record.TotalTokens)
	}
	markers := captureFrames(record, "out", "transport")
	if len(markers) != 1 || markers[0].Type != "fallback_full" || markers[0].Bytes == 0 {
		t.Fatalf("full replay marker missing or duplicated: %+v", markers)
	}
	rejected := captureFrames(record, "in", store.KindWSError)
	if len(rejected) != 1 {
		t.Fatalf("captured request rejection count = %d, want one", len(rejected))
	}
	var event map[string]any
	if err := json.Unmarshal(captureFrameBytes(t, rejected[0]), &event); err != nil {
		t.Fatal(err)
	}
	if gatewayErrorCode(t, event) != code {
		t.Fatalf("capture lost the original request rejection: %v", event)
	}
	if len(captureFrames(record, "out", store.KindWSFrame)) != 2 || len(captureFrames(record, "in", store.KindWSFrame)) != 2 {
		t.Fatal("capture did not preserve two creates and only the final generation's two ordinary events")
	}
}

func TestGatewayContinuationFullFallbackStopsAtUnsafeOrRepeatedFailure(t *testing.T) {
	for _, ingress := range []string{"http-sse", "websocket"} {
		for _, mode := range []string{"after_created", "explicit_parent", "rejected_full_retry"} {
			t.Run(ingress+"/"+mode, func(t *testing.T) {
				testGatewayContinuationFallbackBoundary(t, ingress, mode)
			})
		}
	}
}

func fallbackGatewayBoundaryScript(mode string) map[int64][]map[string]any {
	problem := fallbackGatewayRejection("previous_response_not_found")
	script := map[int64][]map[string]any{2: {problem}}
	switch mode {
	case "after_created":
		script[2] = []map[string]any{{"type": "response.created", "response": map[string]any{"id": "already-generating"}}, problem}
	case "rejected_full_retry":
		script[3] = []map[string]any{problem}
	}
	return script
}

func testGatewayContinuationFallbackBoundary(t *testing.T, ingress, mode string) {
	t.Helper()
	b := newFallbackGatewayBackend(fallbackGatewayBoundaryScript(mode))
	h := newHarness(t, b, "websocket-cached")
	t.Cleanup(h.dataPlane.Close)
	exchange := newFallbackGatewayExchange(t, h, ingress)
	firstInput := []any{gatewayUser("start")}
	firstID := fallbackGatewaySuccess(t, exchange(fallbackGatewayCreate(firstInput)))
	fallbackGatewayObservedTurn(t, b)
	full, delta := fallbackGatewayNextInput(firstInput)
	second := fallbackGatewayCreate(full)
	if mode == "explicit_parent" {
		second["previous_response_id"], second["input"] = firstID, delta
	}
	reply := exchange(second)
	assertFallbackGatewayBoundaryReply(t, reply, mode)
	secondTurn := fallbackGatewayObservedTurn(t, b)
	if secondTurn.body["previous_response_id"] != firstID || !reflect.DeepEqual(secondTurn.body["input"], delta) {
		t.Fatalf("boundary fixture did not send the expected continuation: %v", secondTurn.body)
	}
	requests, connections := int64(2), int64(1)
	if mode == "rejected_full_retry" {
		fullTurn := fallbackGatewayObservedTurn(t, b)
		if fullTurn.body["previous_response_id"] != nil || !reflect.DeepEqual(fullTurn.body["input"], full) {
			t.Fatalf("failed replay did not carry full history: %v", fullTurn.body)
		}
		requests, connections = 3, 2
	}
	finishFallbackGateway(t, h, 2)
	assertFallbackGatewayCounts(t, b, requests, connections)
	assertFallbackGatewayFailedLedger(t, h)
}

func assertFallbackGatewayBoundaryReply(t *testing.T, reply fallbackGatewayReply, mode string) {
	t.Helper()
	if gatewayErrorCode(t, reply.terminal) != "previous_response_not_found" {
		t.Fatalf("final rejection was hidden or changed: %v", reply.terminal)
	}
	want := []string{"error"}
	if mode == "after_created" {
		want = []string{"response.created", "error"}
	}
	assertFallbackGatewayEventTypes(t, reply.events, want)
}

func assertFallbackGatewayFailedLedger(t *testing.T, h *testHarness) {
	t.Helper()
	rows := fallbackGatewayUsageRows(t, h, 2)
	var succeeded, failed int
	var cost int64
	for _, row := range rows {
		if row.Outcome == "succeeded" {
			succeeded++
			assertFallbackGatewayUsage(t, row)
			cost += *row.CostMicros
			continue
		}
		failed++
		if row.Outcome != "failed" || row.InputTokens != nil || row.OutputTokens != nil || row.TotalTokens != nil || row.CostMicros != nil {
			t.Fatalf("rejected attempt invented usage or an extra success: %+v", row)
		}
	}
	if succeeded != 1 || failed != 1 {
		t.Fatalf("logical outcomes = %d succeeded/%d failed, want 1/1", succeeded, failed)
	}
	assertFallbackGatewayCharges(t, h, 1, cost)
}
