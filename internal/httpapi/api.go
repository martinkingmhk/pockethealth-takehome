// Package httpapi is the HTTP transport, built on Echo.
//
// This package owns exactly one decision: how an ingest outcome is expressed as
// an HTTP response. All the policy lives in internal/ingest, so an MLLP
// listener could be added beside this one without touching it.
//
// The status code contract, which is the load-bearing part of this service:
//
//	2xx — we hold your message and we processed it. Stop retrying.
//	4xx — we hold your message, it cannot be processed, and it is in
//	      the dead letter queue with a reason. Retrying identical bytes cannot
//	      change the answer.
//	5xx — we hold your message. Retrying is the correct remedy.
//
// Woodbine's sender retries on any non-2xx, so 4xx here does mean they will
// keep retrying something that can never succeed. That is a known and accepted
// cost of keeping HTTP semantics honest; the mitigation is rate limiting, not a
// status code. See README.
package httpapi

import (
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"

	"github.com/martinkinghello/hl7-server/internal/ingest"
	"github.com/martinkinghello/hl7-server/internal/store"
)

// API wires the HTTP handlers to the ingest service and the store.
type API struct {
	ingest  *ingest.Service
	store   *store.Store
	log     *slog.Logger
	maxBody int64
}

// retryAfterSeconds is the backoff hinted to a sender whose message looked
// truncated. Deliberately conservative: the point is to pace a retry, not to
// promise the next one will land.
const retryAfterSeconds = "60"

// New builds an API. maxBody caps the accepted request body in bytes.
func New(svc *ingest.Service, st *store.Store, log *slog.Logger, maxBody int64) *API {
	return &API{ingest: svc, store: st, log: log, maxBody: maxBody}
}

// Router builds the Echo instance.
func (a *API) Router() *echo.Echo {
	e := echo.New()

	// We emit our own structured startup line; Echo's banner would be
	// unparseable noise in the middle of JSON logs.
	e.HideBanner = true
	e.HidePort = true

	// Do not derive the client address from X-Forwarded-For or X-Real-IP.
	// Echo's default RealIP() trusts those headers, and this address is written
	// into the audit trail — a client-supplied value there would be worse than
	// no value at all. When a real proxy appears this becomes an explicit trust
	// setting, never a blanket one.
	e.IPExtractor = echo.ExtractIPDirect()

	// Echo's default error envelope is {"message": ...}, including for the 404s
	// and 405s the router raises itself. Left alone we would ship two error
	// shapes in one API.
	e.HTTPErrorHandler = a.errorHandler

	e.Use(middleware.Recover(), a.requestLogger())

	e.POST("/messages", a.handleIngest)
	e.GET("/messages", a.handleListMessages)
	e.GET("/messages/:id", a.handleGetMessage)
	e.GET("/raw/:id", a.handleGetRaw)
	e.GET("/dead-letters", a.handleListDeadLetters)
	e.GET("/stats", a.handleStats)
	e.GET("/healthz", a.handleHealth)
	// Echo does not route HEAD to a GET handler the way net/http's mux does,
	// and health checkers reasonably use HEAD.
	e.HEAD("/healthz", a.handleHealth)

	return e
}

func (a *API) handleIngest(c echo.Context) error {
	receivedAt := time.Now().UTC()
	req := c.Request()

	// Cap the body before reading a byte of it. Deliberately not Echo's
	// middleware.BodyLimit: that consults Content-Length first, which the
	// client controls and can understate. MaxBytesReader enforces the ceiling
	// on the actual read.
	req.Body = http.MaxBytesReader(c.Response(), req.Body, a.maxBody)

	payload, err := io.ReadAll(req.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			a.log.Warn("payload too large", "limit_bytes", a.maxBody, "remote", remoteIP(c))
			return echo.NewHTTPError(http.StatusRequestEntityTooLarge, "payload exceeds limit")
		}
		// The body was cut off in transit: we never received the whole request,
		// so we do not have the message. This is the transient truncation case
		// — distinct from a complete request whose HL7 content is truncated —
		// and a retry genuinely fixes it. 5xx, per the contract above.
		a.log.Error("incomplete request body", "err", err, "remote", remoteIP(c))
		return echo.NewHTTPError(http.StatusInternalServerError,
			"did not receive a complete message; please retry")
	}

	if len(payload) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "empty payload")
	}

	receipt, err := a.ingest.Ingest(req.Context(), payload, ingest.Meta{
		ReceivedAt: receivedAt,
		RemoteAddr: remoteIP(c),
		// Recorded, never enforced. Real HL7 senders variously use text/plain,
		// application/hl7-v2+er7, application/octet-stream, or nothing at all;
		// rejecting on it would fail the integration for a cosmetic reason.
		ContentType: req.Header.Get(echo.HeaderContentType),
	})
	if err != nil {
		// We could not durably store it. Never tell a sender we have a message
		// we do not have.
		a.log.Error("ingest failed", "err", err, "remote", remoteIP(c))
		return echo.NewHTTPError(http.StatusInternalServerError,
			"could not store message; please retry")
	}

	if receipt.Result == ingest.ResultDeadLettered {
		body := map[string]any{
			"error":         "message could not be processed",
			"result":        receipt.Result,
			"reason_code":   receipt.ReasonCode,
			"reason_detail": receipt.ReasonDetail,
			// An inference about cause, not a rule that was broken. Surfaced
			// separately so nobody reads a guess as a verdict.
			"likely_truncated": receipt.LikelyTruncated,
			"raw_message_id":   receipt.RawID,
		}

		// A message whose damage is confined to the tail was almost certainly
		// interrupted rather than built wrong: a sender that mis-maps a field
		// leaves a hole with later fields still present, while a clean run-off
		// the end is what an interrupted write looks like. That is the one
		// rejection where the sender resending may genuinely produce a
		// complete message, so it is answered as retryable.
		//
		// 503 with Retry-After rather than a bare 500: it is the code HTTP
		// defines for "try again later", and the header turns an unbounded
		// retry into a paced one — which matters because this is the only
		// dead-lettered outcome we actively invite a sender to repeat.
		if receipt.LikelyTruncated {
			body["retryable"] = true
			c.Response().Header().Set("Retry-After", retryAfterSeconds)
			a.log.Warn("truncated message answered as retryable",
				"raw_message_id", receipt.RawID,
				"reason", receipt.ReasonCode,
				"remote", remoteIP(c))
			return c.JSON(http.StatusServiceUnavailable, body)
		}

		// 422 rather than 400: the HTTP request itself was perfectly well
		// formed. What we cannot process is the HL7 inside it, and no amount
		// of resending the same bytes will change that.
		body["retryable"] = false
		return c.JSON(http.StatusUnprocessableEntity, body)
	}

	// 202 rather than 200: we have taken custody and stored the message, but
	// nothing downstream has consumed it yet.
	return c.JSON(http.StatusAccepted, receipt)
}

func (a *API) handleListMessages(c echo.Context) error {
	limit, _ := strconv.Atoi(c.QueryParam("limit"))
	includeSuperseded := truthy(c.QueryParam("include_superseded"))

	msgs, err := a.store.ListMessages(c.Request().Context(), limit, includeSuperseded)
	if err != nil {
		a.log.Error("listing messages", "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "could not list messages")
	}
	a.store.Audit(c.Request().Context(), store.ActionListMessages, remoteIP(c),
		"count="+strconv.Itoa(len(msgs)), nil)

	return c.JSON(http.StatusOK, map[string]any{
		"count":              len(msgs),
		"include_superseded": includeSuperseded,
		"messages":           msgs,
	})
}

func (a *API) handleGetMessage(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid id")
	}

	m, orders, err := a.store.GetMessage(c.Request().Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, "no such message")
	}
	if err != nil {
		a.log.Error("fetching message", "err", err, "id", id)
		return echo.NewHTTPError(http.StatusInternalServerError, "could not fetch message")
	}

	// Reading a stored report is access to PHI, and Maya's one hard
	// requirement is that PHI access is audit-logged. The audit row carries
	// identifiers only.
	a.store.Audit(c.Request().Context(), store.ActionReadMessage, remoteIP(c),
		"control_id="+m.ControlID, &m.ID)

	// One entry per order (ORDER_OBSERVATION group), each carrying its own
	// observations — a message with results for two orders comes back as two
	// entries here, not one report with the second order's results missing.
	return c.JSON(http.StatusOK, map[string]any{
		"message": m,
		"orders":  orders,
	})
}

func (a *API) handleGetRaw(c echo.Context) error {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid id")
	}

	m, err := a.store.GetRaw(c.Request().Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, "no such raw message")
	}
	if err != nil {
		a.log.Error("fetching raw message", "err", err, "id", id)
		return echo.NewHTTPError(http.StatusInternalServerError, "could not fetch raw message")
	}

	a.store.Audit(c.Request().Context(), store.ActionReadRaw, remoteIP(c),
		"raw_message_id="+strconv.FormatInt(m.ID, 10), nil)

	// Returned as stored, byte for byte, \r terminators and all.
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", m.Body)
}

func (a *API) handleListDeadLetters(c echo.Context) error {
	limit, _ := strconv.Atoi(c.QueryParam("limit"))
	dls, err := a.store.ListDeadLetters(c.Request().Context(), limit)
	if err != nil {
		a.log.Error("listing dead letters", "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "could not list dead letters")
	}
	a.store.Audit(c.Request().Context(), store.ActionListDeadLetters, remoteIP(c),
		"count="+strconv.Itoa(len(dls)), nil)

	return c.JSON(http.StatusOK, map[string]any{
		"count":        len(dls),
		"dead_letters": dls,
	})
}

// handleStats is the operational view: how much arrived, and how much of it we
// could not use. This is the thing that makes a broken provider feed visible
// without anyone reading raw bytes.
func (a *API) handleStats(c echo.Context) error {
	counts, err := a.store.CountByOutcome(c.Request().Context())
	if err != nil {
		a.log.Error("counting outcomes", "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "could not compute stats")
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	return c.JSON(http.StatusOK, map[string]any{
		"total":      total,
		"by_outcome": counts,
	})
}

func (a *API) handleHealth(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// errorHandler renders every error as {"error": ...}, including the router's
// own 404 and 405.
func (a *API) errorHandler(err error, c echo.Context) {
	if c.Response().Committed {
		return
	}

	code := http.StatusInternalServerError
	msg := "internal server error"

	var he *echo.HTTPError
	if errors.As(err, &he) {
		code = he.Code
		if s, ok := he.Message.(string); ok {
			msg = s
		} else {
			msg = http.StatusText(code)
		}
	} else {
		// Unexpected. Log it, but never surface internals to a sender — the
		// message could contain a query fragment or a file path.
		a.log.Error("unhandled error", "err", err, "path", c.Request().URL.Path)
	}

	// Lower-case only Echo's stock phrasing so router errors read like ours. A
	// message a handler set deliberately is left exactly as written; an earlier
	// version normalised by status code instead, which silently rewrote "no
	// such message" into "not found" and threw away the more useful of the two.
	if msg == http.StatusText(code) {
		msg = strings.ToLower(msg)
	}

	if c.Request().Method == http.MethodHead {
		_ = c.NoContent(code)
		return
	}

	body := map[string]any{"error": msg}

	if jerr := c.JSON(code, body); jerr != nil {
		a.log.Error("writing error response", "err", jerr)
	}
}

// requestLogger records one structured line per request. Method, path and
// status are safe to log; bodies are not, and are never touched here.
func (a *API) requestLogger() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			start := time.Now()
			if err := next(c); err != nil {
				// Run the error handler first so the status we log is the
				// status the client actually received.
				c.Error(err)
			}
			a.log.Info("request",
				"method", c.Request().Method,
				"path", c.Request().URL.Path,
				"status", c.Response().Status,
				"duration_ms", time.Since(start).Milliseconds())
			return nil
		}
	}
}

// remoteIP returns the socket peer address. Paired with ExtractIPDirect: we
// record who actually connected, not who a header claims to be.
func remoteIP(c echo.Context) string {
	host, _, err := net.SplitHostPort(c.Request().RemoteAddr)
	if err != nil {
		return c.Request().RemoteAddr
	}
	return host
}

func truthy(s string) bool {
	switch strings.ToLower(s) {
	case "1", "true", "yes", "y":
		return true
	}
	return false
}
