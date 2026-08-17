// Integration tests: real store, real conformance profiles, real ingest
// policy, all wired behind an actual net/http listener via httptest.Server.
// internal/ingest's own tests already pin the policy decisions in isolation;
// these exist to catch what only shows up once HTTP is in the loop — status
// codes, the shared error envelope, MaxBytesReader's interaction with a real
// connection, and whether what a client can GET back matches what it POSTed.
package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/martinkinghello/hl7-server/internal/hl7"
	"github.com/martinkinghello/hl7-server/internal/ingest"
	"github.com/martinkinghello/hl7-server/internal/store"
)

const (
	samplesDir  = "../../samples"
	profileDir  = "../../config/profiles"
	testMaxBody = 1 << 20 // 1 MiB, same as the service default
)

// newTestServer builds the same stack cmd/server builds — real SQLite store,
// the profiles the service actually ships with, the real ingest policy — and
// serves it over a real listener. maxBody lets a test exercise the body-limit
// path with a small ceiling instead of sending a multi-MB payload.
func newTestServer(t *testing.T, maxBody int64) (*httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("opening store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	profiles, err := hl7.LoadRegistry(profileDir)
	if err != nil {
		t.Fatalf("loading conformance profiles: %v", err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := ingest.New(st, profiles, log)
	api := New(svc, st, log, maxBody)

	srv := httptest.NewServer(api.Router())
	t.Cleanup(srv.Close)
	return srv, st
}

func readSample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(samplesDir, name))
	if err != nil {
		t.Fatalf("reading sample: %v", err)
	}
	return b
}

// getJSON GETs url and decodes whatever body comes back, if any — HEAD
// responses and some errors have none.
func getJSON(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body from %s: %v", url, err)
	}
	var body map[string]any
	if len(b) > 0 {
		if err := json.Unmarshal(b, &body); err != nil {
			t.Fatalf("decoding response from %s: %v (body: %s)", url, err, b)
		}
	}
	return resp.StatusCode, body
}

// postSample POSTs a sample file to /messages and decodes the JSON receipt.
// Only 202, 422 and 503 are valid outcomes of a durable ingest: accepted,
// permanently unprocessable, or unprocessable-but-worth-resending. Anything
// else is a bug, not a case for the caller to handle.
func postSample(t *testing.T, srv *httptest.Server, name string) (int, map[string]any) {
	t.Helper()
	status, body, _ := postSampleWithHeaders(t, srv, name)
	return status, body
}

// postSampleWithHeaders is postSample plus the response headers, for the
// Retry-After assertion on the truncated path.
func postSampleWithHeaders(t *testing.T, srv *httptest.Server, name string) (int, map[string]any, http.Header) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/messages", "text/plain", bytes.NewReader(readSample(t, name)))
	if err != nil {
		t.Fatalf("POST /messages(%s): %v", name, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusUnprocessableEntity, http.StatusServiceUnavailable:
	default:
		t.Fatalf("POST /messages(%s) = %d, want 202, 422 or 503", name, resp.StatusCode)
	}

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding response for %s: %v", name, err)
	}
	return resp.StatusCode, body, resp.Header
}

func num(t *testing.T, v any, field string) int64 {
	t.Helper()
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("field %q = %v (%T), want a number", field, v, v)
	}
	return int64(f)
}

// TestHTTPIngestAccepted checks the full round trip for a clean message: the
// receipt names real IDs, and what a client fetches back through GET
// /messages and GET /raw matches what was actually POSTed — not a
// reserialized approximation of it.
func TestHTTPIngestAccepted(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	status, receipt := postSample(t, srv, "02_oru_valid_01.hl7")
	if status != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", status)
	}
	if receipt["result"] != "accepted" {
		t.Errorf("result = %v, want accepted", receipt["result"])
	}
	rawID := num(t, receipt["raw_message_id"], "raw_message_id")
	msgID := num(t, receipt["message_id"], "message_id")
	if rawID == 0 || msgID == 0 {
		t.Fatalf("receipt did not name durable ids: raw=%d message=%d", rawID, msgID)
	}

	getStatus, getBody := getJSON(t, fmt.Sprintf("%s/messages/%d", srv.URL, msgID))
	if getStatus != http.StatusOK {
		t.Fatalf("GET /messages/%d = %d, want 200", msgID, getStatus)
	}
	msg, ok := getBody["message"].(map[string]any)
	if !ok {
		t.Fatalf("response has no \"message\" object: %v", getBody)
	}
	if msg["patient_family_name"] != "DOE" {
		t.Errorf("patient_family_name = %v, want DOE", msg["patient_family_name"])
	}
	orders, ok := getBody["orders"].([]any)
	if !ok || len(orders) != 1 {
		t.Fatalf("orders = %v, want exactly 1 for GET /messages/%d", getBody["orders"], msgID)
	}
	order, ok := orders[0].(map[string]any)
	if !ok {
		t.Fatalf("order 0 is not an object: %v", orders[0])
	}
	if obs, ok := order["observations"].([]any); !ok || len(obs) == 0 {
		t.Errorf("observations missing from order 0 of GET /messages/%d: %v", msgID, order["observations"])
	}

	rawResp, err := http.Get(fmt.Sprintf("%s/raw/%d", srv.URL, rawID))
	if err != nil {
		t.Fatalf("GET /raw/%d: %v", rawID, err)
	}
	defer rawResp.Body.Close()
	gotRaw, err := io.ReadAll(rawResp.Body)
	if err != nil {
		t.Fatalf("reading /raw/%d: %v", rawID, err)
	}
	if !bytes.Equal(gotRaw, readSample(t, "02_oru_valid_01.hl7")) {
		t.Error("GET /raw did not return the exact bytes that were POSTed")
	}
	if ct := rawResp.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
}

// TestHTTPIngestSuperseded pins the same-sender-repeats-a-control-id path over
// HTTP: the second receipt must say superseded, carry version 2, and point
// back at the id the first receipt returned.
func TestHTTPIngestSuperseded(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	firstStatus, first := postSample(t, srv, "02_oru_valid_01.hl7")
	if firstStatus != http.StatusAccepted || first["result"] != "accepted" {
		t.Fatalf("first ingest: status=%d result=%v", firstStatus, first["result"])
	}
	firstMsgID := num(t, first["message_id"], "message_id")

	secondStatus, second := postSample(t, srv, "04_oru_duplicate_retry.hl7")
	if secondStatus != http.StatusAccepted {
		t.Fatalf("second ingest: status = %d, want 202 — a supersede is still a successful ingest", secondStatus)
	}
	if second["result"] != "superseded" {
		t.Errorf("result = %v, want superseded", second["result"])
	}
	if got := num(t, second["version"], "version"); got != 2 {
		t.Errorf("version = %d, want 2", got)
	}
	if got := num(t, second["superseded_message_id"], "superseded_message_id"); got != firstMsgID {
		t.Errorf("superseded_message_id = %d, want %d", got, firstMsgID)
	}
}

// TestHTTPIngestDeadLettered checks the 422 path: the response must still
// name the raw id (we hold the message even though we could not use it), and
// the bytes must actually be visible in /dead-letters afterward — a 4xx is a
// promise that the payload is in the queue, not a promise that it was
// discarded quietly.
func TestHTTPIngestDeadLettered(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	status, body := postSample(t, srv, "05_malformed.hl7")
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", status)
	}
	if body["result"] != "dead_lettered" {
		t.Errorf("result = %v, want dead_lettered", body["result"])
	}
	if body["reason_code"] != "missing_required_field" {
		t.Errorf("reason_code = %v", body["reason_code"])
	}
	if s, _ := body["reason_detail"].(string); s == "" {
		t.Error("reason_detail is empty; nothing for an operator to triage on")
	}
	if num(t, body["raw_message_id"], "raw_message_id") == 0 {
		t.Error("raw_message_id is 0; a 422 must still mean we hold the message")
	}

	dlStatus, dl := getJSON(t, srv.URL+"/dead-letters")
	if dlStatus != http.StatusOK {
		t.Fatalf("GET /dead-letters = %d", dlStatus)
	}
	if got := num(t, dl["count"], "count"); got != 1 {
		t.Errorf("dead letter count = %d, want 1", got)
	}
}

// TestHTTPIngestTruncatedIsRetryable is the one dead-lettered outcome answered
// as retryable, and the reason is the inference itself: damage confined to the
// tail is what an interrupted write looks like, whereas a sender that mis-maps
// a field leaves a hole with later fields still present. Only the first can be
// fixed by sending the same message again.
//
// Sample 05 is the control — broken throughout, not truncated, and still 422.
func TestHTTPIngestTruncatedIsRetryable(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	status, body, hdr := postSampleWithHeaders(t, srv, "07_malformed_truncated.hl7")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", status)
	}
	if body["likely_truncated"] != true {
		t.Errorf("likely_truncated = %v, want true", body["likely_truncated"])
	}
	if body["retryable"] != true {
		t.Errorf("retryable = %v, want true", body["retryable"])
	}
	// A retry we invite without pacing is a retry storm we asked for.
	if got := hdr.Get("Retry-After"); got == "" {
		t.Error("no Retry-After header on a response that invites a resend")
	}

	// Retryable does not mean discarded: we still hold the bytes and the
	// reason, so a truncation that never resolves is still triageable.
	if num(t, body["raw_message_id"], "raw_message_id") == 0 {
		t.Error("raw_message_id is 0; we must still hold the payload")
	}
	if _, dl := getJSON(t, srv.URL+"/dead-letters"); num(t, dl["count"], "count") != 1 {
		t.Error("truncated message is not in the dead letter queue")
	}

	// The control: malformed but not truncated stays permanently rejected.
	ctrlStatus, ctrl := postSample(t, srv, "05_malformed.hl7")
	if ctrlStatus != http.StatusUnprocessableEntity {
		t.Errorf("05 status = %d, want 422 — only truncation is retryable", ctrlStatus)
	}
	if ctrl["retryable"] != false {
		t.Errorf("05 retryable = %v, want false", ctrl["retryable"])
	}
}

// TestHTTPIngestUnsupported: valid HL7 of a type we don't handle is not a
// failure, so it must come back 202, not 4xx — the whole point of the
// distinction the review flagged between "broken" and "not ours".
func TestHTTPIngestUnsupported(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	status, body := postSample(t, srv, "08_adt_wrong_type.hl7")
	if status != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 — unsupported HL7 is stored, not rejected", status)
	}
	if body["result"] != "unsupported_message_type" {
		t.Errorf("result = %v", body["result"])
	}
}

// TestHTTPEmptyPayload: an empty body is caught before it ever reaches the
// parser, and is a client error, not "we failed to receive it".
func TestHTTPEmptyPayload(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	resp, err := http.Post(srv.URL+"/messages", "text/plain", bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if body["error"] != "empty payload" {
		t.Errorf("error = %v, want \"empty payload\"", body["error"])
	}
}

// TestHTTPPayloadTooLarge exercises http.MaxBytesReader over a real
// connection rather than a recorder, since that is the only way to prove the
// cutoff is enforced against the actual bytes read and not just a
// Content-Length header the client controls.
func TestHTTPPayloadTooLarge(t *testing.T) {
	srv, _ := newTestServer(t, 64) // tiny cap; every real sample exceeds it

	payload := bytes.Repeat([]byte("A"), 4096)
	resp, err := http.Post(srv.URL+"/messages", "text/plain", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", resp.StatusCode)
	}
}

// TestHTTPGetMessageNotFound and TestHTTPGetMessageInvalidID pin the two ways
// a message lookup can fail, and that both come back through the shared
// {"error": ...} envelope rather than a raw driver error or Echo's default
// shape.
func TestHTTPGetMessageNotFound(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	status, body := getJSON(t, srv.URL+"/messages/999999")
	if status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", status)
	}
	if body["error"] != "no such message" {
		t.Errorf("error = %v", body["error"])
	}
}

func TestHTTPGetMessageInvalidID(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	status, body := getJSON(t, srv.URL+"/messages/not-a-number")
	if status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", status)
	}
	if body["error"] != "invalid id" {
		t.Errorf("error = %v", body["error"])
	}
}

// TestHTTPUnknownRouteUsesSharedErrorShape: Echo's router raises its own 404
// for a path with no handler, and the custom error handler must reshape that
// into {"error": ...} too — otherwise the API ships two different error
// envelopes depending on whether the failure happened in a handler or in the
// router.
func TestHTTPUnknownRouteUsesSharedErrorShape(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	status, body := getJSON(t, srv.URL+"/nope")
	if status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", status)
	}
	if _, ok := body["error"]; !ok {
		t.Errorf("body = %v, want an \"error\" key — Echo's default {\"message\":...} must not leak through", body)
	}
}

// TestHTTPHealthz checks both verbs the router wires: GET for humans and
// tooling, HEAD because health checkers reasonably use it and Echo does not
// route HEAD to a GET handler automatically.
func TestHTTPHealthz(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	getResp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Errorf("GET /healthz = %d, want 200", getResp.StatusCode)
	}

	headResp, err := http.Head(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("HEAD /healthz: %v", err)
	}
	defer headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		t.Errorf("HEAD /healthz = %d, want 200", headResp.StatusCode)
	}
}

// TestHTTPStats checks the operational view against a known mix of outcomes —
// the thing that is supposed to make a broken provider feed visible without
// anyone reading raw bytes.
func TestHTTPStats(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	postSample(t, srv, "01_oru_valid_minimal.hl7")
	postSample(t, srv, "05_malformed.hl7")
	postSample(t, srv, "08_adt_wrong_type.hl7")

	status, body := getJSON(t, srv.URL+"/stats")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if got := num(t, body["total"], "total"); got != 3 {
		t.Errorf("total = %d, want 3", got)
	}
	byOutcome, ok := body["by_outcome"].(map[string]any)
	if !ok {
		t.Fatalf("by_outcome missing or wrong shape: %v", body["by_outcome"])
	}
	want := map[string]int64{"accepted": 1, "dead_lettered": 1, "unsupported": 1}
	for outcome, wantCount := range want {
		if got := num(t, byOutcome[outcome], outcome); got != wantCount {
			t.Errorf("by_outcome[%s] = %d, want %d", outcome, got, wantCount)
		}
	}
}

// TestHTTPListMessagesIncludeSuperseded checks the query-param toggle:
// superseded rows are hidden by default (the "current" view) and only appear
// with include_superseded=true — the same rule TestDuplicateSupersedes pins
// at the store layer, verified here through the actual query string parsing.
func TestHTTPListMessagesIncludeSuperseded(t *testing.T) {
	srv, _ := newTestServer(t, testMaxBody)

	postSample(t, srv, "02_oru_valid_01.hl7")
	postSample(t, srv, "04_oru_duplicate_retry.hl7") // same control id, supersedes

	_, current := getJSON(t, srv.URL+"/messages")
	if got := num(t, current["count"], "count"); got != 1 {
		t.Errorf("default list count = %d, want 1 (superseded rows hidden by default)", got)
	}

	_, all := getJSON(t, srv.URL+"/messages?include_superseded=true")
	if got := num(t, all["count"], "count"); got != 2 {
		t.Errorf("include_superseded=true count = %d, want 2", got)
	}
}
