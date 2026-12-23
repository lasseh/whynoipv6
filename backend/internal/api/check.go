package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/lasseh/whynoipv6/internal/checker"
	"github.com/lasseh/whynoipv6/internal/domain"
	"github.com/lasseh/whynoipv6/internal/observe"
	"github.com/lasseh/whynoipv6/internal/postgres"
	db "github.com/lasseh/whynoipv6/internal/postgres/db"
)

// CheckEnvelope is the §5.1.2 job body — every key always present.
type CheckEnvelope struct {
	ID          *int64          `json:"id"` // null only on the domain-side dedupe envelope
	Host        string          `json:"host"`
	Status      string          `json:"status"`
	Cached      bool            `json:"cached"`
	CreatedAt   time.Time       `json:"created_at"`
	CompletedAt *time.Time      `json:"completed_at"`
	Error       *string         `json:"error"`
	Result      json.RawMessage `json:"result"`
	Confirmed   *CheckConfirmed `json:"confirmed"`
}

// CheckConfirmed is the read-time confirmed-state block (§5.1.3).
//
// disabled/disabled_reason are here because the domain-side dedupe serves a
// synthetic done envelope from any row scanned inside the window, and
// disabled rows keep getting slow-lane scans (03 §5). Without them a dead
// domain answers status:done with its pre-death statuses and nothing says
// so, while GET /domains/{host} shows disabled:true for the same host.
type CheckConfirmed struct {
	Classification string      `json:"classification"`
	ClassFlags     []string    `json:"class_flags"`
	Saint          bool        `json:"saint"`
	Status         StatusBlock `json:"status"`
	AsOf           *time.Time  `json:"as_of"`
	Disabled       bool        `json:"disabled"`
	DisabledReason *string     `json:"disabled_reason"`
}

// checkJobEnqueueLockID keys the pg_advisory_xact_lock serializing the §6.3
// rate-limit re-check + insert. One global key is enough: the write path is
// capped at rate_global_per_hour, so contention is negligible.
const checkJobEnqueueLockID = int64(0x636865636b6a6f62) // "checkjob"

// postCheck is POST /check — the API's only write path (§5.1.1): async
// enqueue + poll, never synchronous. Processing order is normative.
func (s *Server) postCheck(w http.ResponseWriter, r *http.Request) {
	NoStore(w)

	// 1. Parse + validate: non-JSON → 415; missing/non-string host → 400.
	// A host name needs well under 1 KB — cap the body in the app instead of
	// relying on nginx's client_max_body_size.
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var body struct {
		Host *string `json:"host"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			InvalidParameter(w, r, "request body too large")
			return
		}
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			InvalidParameter(w, r, "host must be a string")
			return
		}
		UnsupportedMediaType(w, r)
		return
	}
	if body.Host == nil {
		InvalidParameter(w, r, "the request body needs a host key")
		return
	}
	host, err := domain.Canonicalize(*body.Host)
	if err != nil || reservedTLD(host) {
		InvalidParameter(w, r, "not a valid public domain name")
		return
	}
	// The consumer's ensure-domain PSL evaluation (ICANN section, no
	// wildcard rule) would fail an unknown-TLD host anyway — reject it at
	// the boundary with a real reason instead of a failed job.
	if _, _, err := domain.PSLParse(host); err != nil {
		InvalidParameter(w, r, "the host is not under a known public-suffix TLD")
		return
	}

	// 2. Rate limit: per-/64-prefix then global (§6.3).
	prefix, ok := ratePrefix(clientIP(r))
	if !ok {
		InvalidParameter(w, r, "client address unavailable")
		return
	}
	ipWin, err := s.checks.RatePrefix(r.Context(), prefix)
	if err != nil {
		InternalError(w, r, err)
		return
	}
	if int(ipWin.N) >= s.opts.RateIPPerHour {
		ra := retryAfter(ipWin.MinCreated)
		rateLimitHeaders(w, s.opts.RateIPPerHour, 0, ra)
		RateLimited(w, r, ra)
		return
	}
	globalWin, err := s.checks.RateGlobal(r.Context())
	if err != nil {
		InternalError(w, r, err)
		return
	}
	if int(globalWin.N) >= s.opts.RateGlobalPerHour {
		ra := retryAfter(globalWin.MinCreated)
		rateLimitHeaders(w, s.opts.RateGlobalPerHour, 0, ra)
		RateLimited(w, r, ra)
		return
	}
	// A dedupe hit inserts nothing, so its headers report the window as
	// read; the 202 below re-emits them with the locked count minus the
	// inserted job.
	rateLimitHeaders(w, s.opts.RateIPPerHour, s.opts.RateIPPerHour-int(ipWin.N), rateWindowSeconds)

	// 3. Lifecycle re-entry — every POST whose host already has a row,
	// including dedupe hits (§5.1.6).
	if err := s.checks.Reentry(r.Context(), host); err != nil {
		InternalError(w, r, err)
		return
	}

	// 4. Dedupe, domain-side: a fresh crawl within the window serves a
	// synthetic done envelope from the latest scan_detail. No job row.
	confirmedRow, confErr := s.checks.Confirmed(r.Context(), host)
	if confErr != nil && !errors.Is(confErr, pgx.ErrNoRows) {
		InternalError(w, r, confErr)
		return
	}
	if confErr == nil && confirmedRow.LastCheckedAt.Valid &&
		time.Since(confirmedRow.LastCheckedAt.Time) < s.opts.DedupeWindow {
		env, ok, err := s.dedupeEnvelope(r, &confirmedRow, host)
		if err != nil {
			InternalError(w, r, err)
			return
		}
		if ok {
			WriteJSON(w, http.StatusOK, env)
			return
		}
	}

	// 5. Dedupe, job-side: a done job within the window replays, cached.
	job, err := s.checks.JobDedupe(r.Context(), host, s.opts.DedupeWindow)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		InternalError(w, r, err)
		return
	}
	if err == nil {
		env, err := s.jobEnvelope(r, &jobFields{
			ID: job.ID, Host: job.Host, Status: string(job.Status), Result: job.Result,
			Error: job.Error, CreatedAt: job.CreatedAt, CompletedAt: job.CompletedAt,
		})
		if err != nil {
			InternalError(w, r, err)
			return
		}
		env.Cached = true
		WriteJSON(w, http.StatusOK, env)
		return
	}

	// 6. Enqueue. The step-2 reads are only the fast-path reject: both caps
	// are re-checked and the row inserted in one transaction under a
	// transaction-scoped advisory lock (EnqueueLocked), so concurrent
	// requests cannot race the check-then-insert past the limits.
	requester, err := netip.ParseAddr(clientIP(r))
	if err != nil {
		InvalidParameter(w, r, "client address unavailable")
		return
	}
	// Unmap like ratePrefix does: a ::ffff:a.b.c.d requester would be stored
	// as an AF_INET6 inet and never match its own a.b.c.d/32 window.
	requester = requester.Unmap()
	out, err := s.checks.EnqueueLocked(r.Context(), host, requester, prefix,
		s.opts.RateIPPerHour, s.opts.RateGlobalPerHour)
	if err != nil {
		InternalError(w, r, err)
		return
	}
	if out.OverIP {
		ra := retryAfter(out.IPWindow.MinCreated)
		rateLimitHeaders(w, s.opts.RateIPPerHour, 0, ra)
		RateLimited(w, r, ra)
		return
	}
	if out.OverGlobal {
		ra := retryAfter(out.GlobalWindow.MinCreated)
		rateLimitHeaders(w, s.opts.RateGlobalPerHour, 0, ra)
		RateLimited(w, r, ra)
		return
	}
	// Refresh the headers with the locked count — the step-2 read may be
	// stale — minus the job just inserted.
	rateLimitHeaders(w, s.opts.RateIPPerHour, s.opts.RateIPPerHour-int(out.IPWindow.N)-1, rateWindowSeconds)
	w.Header().Set("Location", "/check/"+strconv.FormatInt(out.ID, 10))
	WriteJSON(w, http.StatusAccepted, map[string]any{
		"id": out.ID, "host": host, "status": "pending",
		"created_at": out.CreatedAt.UTC(),
	})
}

// getCheck is GET /check/{id} (§5.1.2): non-numeric or missing → 404;
// terminal jobs cache public max-age=60, in-flight stays no-store.
func (s *Server) getCheck(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id < 1 {
		NotFound(w, r, "Check not found", "Check jobs are keyed by their integer id.")
		return
	}
	job, err := s.checks.JobByID(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		NotFound(w, r, "Check not found", "No such check job.")
		return
	}
	if err != nil {
		InternalError(w, r, err)
		return
	}
	env, err := s.jobEnvelope(r, &jobFields{
		ID: job.ID, Host: job.Host, Status: string(job.Status), Result: job.Result,
		Error: job.Error, CreatedAt: job.CreatedAt, CompletedAt: job.CompletedAt,
	})
	if err != nil {
		InternalError(w, r, err)
		return
	}
	if env.Status == "done" || env.Status == "failed" {
		w.Header().Set("Cache-Control", "public, max-age=60")
	} else {
		NoStore(w)
	}
	WriteJSON(w, http.StatusOK, env)
}

// getLatestCheck is GET /check/latest?host= — the read side of the
// shareable /check/{domain} links (§5.1.7): the freshest stored result for a
// host within live_check.link_ttl, from either source the POST dedupe uses —
// the latest crawl of a tracked domain, or the newest done job if it is
// newer than that crawl. Read-only, never rate-limited; a miss is 404 and
// the client decides whether to enqueue a fresh check.
func (s *Server) getLatestCheck(w http.ResponseWriter, r *http.Request) {
	host, err := domain.Canonicalize(r.URL.Query().Get("host"))
	if err != nil {
		InvalidParameter(w, r, "not a valid domain name")
		return
	}

	job, jobErr := s.checks.JobDedupe(r.Context(), host, s.opts.LinkTTL)
	if jobErr != nil && !errors.Is(jobErr, pgx.ErrNoRows) {
		InternalError(w, r, jobErr)
		return
	}

	// Source 1 — tracked domain with a crawl inside the TTL, unless a live
	// check finished after it: the link must show the result it was made from.
	confirmedRow, confErr := s.checks.Confirmed(r.Context(), host)
	if confErr != nil && !errors.Is(confErr, pgx.ErrNoRows) {
		InternalError(w, r, confErr)
		return
	}
	if confErr == nil && confirmedRow.LastCheckedAt.Valid &&
		time.Since(confirmedRow.LastCheckedAt.Time) < s.opts.LinkTTL &&
		(jobErr != nil || job.CompletedAt.Time.Before(confirmedRow.LastCheckedAt.Time)) {
		env, ok, err := s.dedupeEnvelope(r, &confirmedRow, host)
		if err != nil {
			InternalError(w, r, err)
			return
		}
		if ok {
			w.Header().Set("Cache-Control", "public, max-age=60")
			WriteJSON(w, http.StatusOK, env)
			return
		}
	}

	// Source 2 — the newest done live-check job inside the TTL.
	if jobErr == nil {
		env, err := s.jobEnvelope(r, &jobFields{
			ID: job.ID, Host: job.Host, Status: string(job.Status), Result: job.Result,
			Error: job.Error, CreatedAt: job.CreatedAt, CompletedAt: job.CompletedAt,
		})
		if err != nil {
			InternalError(w, r, err)
			return
		}
		env.Cached = true
		w.Header().Set("Cache-Control", "public, max-age=60")
		WriteJSON(w, http.StatusOK, env)
		return
	}

	NotFound(w, r, "No recent check", "No stored result for this host inside the retention window.")
}

type jobFields struct {
	ID          int64
	Host        string
	Status      string
	Result      []byte
	Error       *string
	CreatedAt   pgtype.Timestamptz
	CompletedAt pgtype.Timestamptz
}

// jobEnvelope assembles the §5.1.2 body; confirmed is computed at read time.
// Only "no domain row" leaves confirmed null — any other read failure is
// the caller's 500, never a cacheable body claiming nothing is confirmed.
func (s *Server) jobEnvelope(r *http.Request, j *jobFields) (CheckEnvelope, error) {
	id := j.ID
	env := CheckEnvelope{
		ID: &id, Host: j.Host, Status: j.Status,
		CreatedAt:   j.CreatedAt.Time.UTC(),
		CompletedAt: postgres.TimePtr(j.CompletedAt),
		Error:       j.Error,
	}
	if j.Result != nil {
		env.Result = json.RawMessage(j.Result)
	}
	row, err := s.checks.Confirmed(r.Context(), j.Host)
	switch {
	case err == nil:
		env.Confirmed = confirmedBlock(&row)
	case !errors.Is(err, pgx.ErrNoRows):
		return CheckEnvelope{}, fmt.Errorf("confirmed state for %s: %w", j.Host, err)
	}
	return env, nil
}

// storedEvidence renders the latest stored scan_detail through the shared
// live mapper — the §5.1.3 result shape, never the raw engine
// serialization (07 §4.3). The stored detail is a real crawl: preflight was
// necessarily fresh at scan time, so both clock inputs anchor to the scan
// timestamp. Returns (nil, nil) when there is no stored detail or it cannot
// be parsed; a non-ErrNoRows failure is returned as an error.
func (s *Server) storedEvidence(r *http.Request, domainID int64, host string,
	kind db.DomainKind, scanTS time.Time,
) (json.RawMessage, error) {
	raw, err := s.checks.LatestScanDetail(r.Context(), domainID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	var sr checker.ScanResult
	if err := json.Unmarshal(raw, &sr); err != nil {
		slog.Warn("evidence detail unparseable, omitted", "domain", host, "err", err.Error())
		return nil, nil
	}
	links := s.checks.LiveLinks(r.Context(), sr, s.opts.ResourcesEnabled)
	result := observe.MapLiveResult(domain.Kind(kind), sr, scanTS, scanTS, links, s.opts.ResourcesEnabled)
	resultRaw, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("marshal evidence: %w", err)
	}
	return resultRaw, nil
}

// dedupeEnvelope builds the §5.1.1 step-4 synthetic done envelope from the
// latest scan_detail via the shared mapper. ok=false means there is no
// usable stored detail (the caller falls through); an error is a failed
// read, which must not fall through into a fresh enqueue.
func (s *Server) dedupeEnvelope(r *http.Request, row *db.DomainConfirmedRow, host string) (CheckEnvelope, bool, error) {
	scanTS := row.LastCheckedAt.Time.UTC()
	ev, err := s.storedEvidence(r, row.ID, host, row.Kind, scanTS)
	if err != nil {
		return CheckEnvelope{}, false, fmt.Errorf("stored evidence for %s: %w", host, err)
	}
	if ev == nil {
		return CheckEnvelope{}, false, nil
	}
	return CheckEnvelope{
		ID: nil, Host: host, Status: "done", Cached: true,
		CreatedAt: scanTS, CompletedAt: &scanTS,
		Result:    ev,
		Confirmed: confirmedBlock(row),
	}, true, nil
}

// confirmedBlock maps the domain row to the §5.1.3 confirmed object; nil
// when nothing is confirmed yet (all six statuses NULL).
func confirmedBlock(row *db.DomainConfirmedRow) *CheckConfirmed {
	sextet := row.Confirmed()
	if sextet.AllNull() {
		return nil
	}
	flags := row.ClassFlags
	if flags == nil {
		flags = []string{}
	}
	block := &CheckConfirmed{
		Classification: string(row.Classification),
		ClassFlags:     flags,
		Saint:          row.Saint,
		Status:         statusBlockTyped(&sextet),
		AsOf:           postgres.TimePtr(row.LastCheckedAt),
		Disabled:       row.Disabled,
	}
	if row.DisabledReason != nil {
		reason := string(*row.DisabledReason)
		block.DisabledReason = &reason
	}
	return block
}

// ratePrefix keys the limiter: /64 for IPv6, exact address for IPv4
// (§6.3). IPv4-mapped forms are unmapped first — Prefix(32) on the mapped
// 128-bit form would collapse every ::ffff:a.b.c.d client into ::/32.
func ratePrefix(ip string) (netip.Prefix, bool) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return netip.Prefix{}, false
	}
	addr = addr.Unmap()
	bits := 32
	if addr.Is6() {
		bits = 64
	}
	p, err := addr.Prefix(bits)
	if err != nil {
		return netip.Prefix{}, false
	}
	return p, true
}

// retryAfter = ceil(3600 − (now − min(created_at))) (§5.1.1 step 2).
// min(created_at) scans as an untyped value (time.Time or nil).
func retryAfter(minCreated any) int {
	t, ok := minCreated.(time.Time)
	if !ok {
		return rateWindowSeconds
	}
	secs := rateWindowSeconds - time.Since(t).Seconds()
	if secs < 1 {
		return 1
	}
	return int(math.Ceil(secs))
}

// rateWindowSeconds is the §6.3 sliding window, as advertised in the headers.
const rateWindowSeconds = 3600

// rateLimitHeaders emits the structured-field rate-limit headers; reset is
// the seconds until the window admits another request (the full window on
// a pass, the computed Retry-After on a 429).
func rateLimitHeaders(w http.ResponseWriter, limit, remaining, reset int) {
	if remaining < 0 {
		remaining = 0
	}
	w.Header().Set("RateLimit", fmt.Sprintf("limit=%d, remaining=%d, reset=%d", limit, remaining, reset))
	w.Header().Set("RateLimit-Policy", fmt.Sprintf("%d;w=%d", limit, rateWindowSeconds))
}

func pgInterval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}
