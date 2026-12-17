package backend

// Source check and error mapping (2026-12-16, real incident): every
// capture started failing with 40 lines of ffmpeg build banner ending
// in "HTTP error 503 Service Unavailable", while Setup still said the
// Plex server was "reachable". The real cause — ClipHanger's stored
// Plex sign-in had gone stale — took a long guessing session to find.
//
// Two fixes live here. CheckSource makes one small authenticated
// request for the first KiB of the exact URL ffmpeg is about to read,
// with the exact credential ffmpeg would send, so a refused sign-in or
// a missing file fails the job with one plain sentence BEFORE ffmpeg
// ever runs. And StatusError/TransportError are the single place that
// turns an HTTP status or a network error into that sentence, shared
// by job failures and the per-server health check alike so the two can
// never word the same problem differently.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/sreenathkc/cliphanger/internal/model"
)

// Problem codes — also what model.ServerHealth.Problem carries.
const (
	ProblemUnreachable   = "unreachable"
	ProblemSignIn        = "signin"
	ProblemNotFound      = "notfound"
	ProblemOutsideSource = "outside_source"
	ProblemOther         = "other"
)

// SourceError is a failure reading a source, already explained for a
// human. Error() is ONLY that short message — safe for a job's Error
// field and the client API, since it's built from fixed text and a
// status code, never from a URL or a server's response body. The
// underlying cause (which can embed a URL) is kept for errors.Is/As
// but deliberately not part of the message.
type SourceError struct {
	Kind    model.ServerKind
	Status  int // HTTP status, 0 for a network-level failure
	Problem string
	Message string
	// OnFile is true when this came from reading the video file itself
	// (CheckSource), false when it came from the server's API. Plex
	// can accept a token for one and refuse it for the other.
	OnFile bool
	cause  error
}

func (e *SourceError) Error() string { return e.Message }
func (e *SourceError) Unwrap() error { return e.cause }

// AsSourceError is errors.As for *SourceError, for callers outside
// this package that want the short message instead of a wrapped chain.
func AsSourceError(err error) (*SourceError, bool) {
	var se *SourceError
	if errors.As(err, &se) {
		return se, true
	}
	return nil, false
}

// serverLabel is the name a person would use for this kind of server.
func serverLabel(kind model.ServerKind) string {
	switch kind {
	case model.KindPlex:
		return "Plex"
	case model.KindKodi:
		return "Kodi"
	case model.KindJellyfin:
		return "Jellyfin"
	case model.KindLocal:
		return "The local mount"
	}
	return "The server"
}

// StatusError maps an HTTP status from a request ClipHanger made with
// its stored credential to a short, actionable message. Returns nil for
// a status that means "readable" (200, 206). what is "this file" for a
// file read, or "the library" for an API call, and only changes the
// wording of the not-found and generic cases.
func StatusError(kind model.ServerKind, status int, what string) *SourceError {
	if status == http.StatusOK || status == http.StatusPartialContent {
		return nil
	}
	label := serverLabel(kind)
	e := &SourceError{Kind: kind, Status: status, Problem: ProblemOther}

	switch {
	// Plex answers a stale or revoked token on /library/parts with 503,
	// not 401 — confirmed in the 2026-12-16 incident: the same URL
	// worked in a browser with a fresh token. So for Plex 503 is a
	// sign-in problem first, whatever the status text says.
	case kind == model.KindPlex && (status == 401 || status == 403 || status == 503):
		e.Problem = ProblemSignIn
		e.Message = fmt.Sprintf("Plex refused ClipHanger's sign-in (HTTP %d). It may have expired: open Setup and use Sign in with Plex again.", status)
	case kind == model.KindJellyfin && (status == 401 || status == 403):
		e.Problem = ProblemSignIn
		e.Message = fmt.Sprintf("Jellyfin refused ClipHanger's API key (HTTP %d). It may have been revoked: open Setup, remove this server and add it again with a new API key.", status)
	case kind == model.KindKodi && (status == 401 || status == 403) && what == "this file":
		// docs/SERVER-NOTES.md, confirmed failure mode: Kodi's VFS
		// answers 401 — not 404 — for a file outside a configured
		// source, which reads as an auth problem unless said outright.
		e.Problem = ProblemOutsideSource
		e.Message = fmt.Sprintf("Kodi refused to serve this file (HTTP %d). It's outside a configured Kodi source, or Kodi's username/password changed: add the folder as a source in Kodi, set a local path mapping for this server in Setup, or check the credentials.", status)
	case kind == model.KindKodi && (status == 401 || status == 403):
		e.Problem = ProblemSignIn
		e.Message = fmt.Sprintf("Kodi refused ClipHanger's username/password (HTTP %d). Check them in Kodi (Settings → Services → Control) and in Setup.", status)
	case status == http.StatusNotFound || status == http.StatusGone:
		e.Problem = ProblemNotFound
		e.Message = fmt.Sprintf("%s can't find %s (HTTP %d). Rescan the library.", label, what, status)
	case status == http.StatusServiceUnavailable:
		e.Message = fmt.Sprintf("%s is temporarily unavailable (HTTP 503). It may be starting up or busy: try again shortly.", label)
	case status >= 500:
		e.Message = fmt.Sprintf("%s hit an internal error reading %s (HTTP %d). Check the server's own logs.", label, what, status)
	default:
		e.Message = fmt.Sprintf("%s answered HTTP %d when ClipHanger tried to read %s.", label, status, what)
	}
	return e
}

// TransportError maps a failure to get any HTTP answer at all. A
// timeout, a refused connection, an unreachable host or a DNS failure
// all mean the same thing to a person: nothing answered.
func TransportError(kind model.ServerKind, err error) *SourceError {
	label := serverLabel(kind)
	if isNoAnswer(err) {
		return &SourceError{Kind: kind, Problem: ProblemUnreachable, cause: err,
			Message: fmt.Sprintf("%s didn't respond. It or its storage may be asleep or offline.", label)}
	}
	return &SourceError{Kind: kind, Problem: ProblemOther, cause: err,
		Message: fmt.Sprintf("Couldn't read from %s: %s", label, Redact(rootCause(err).Error()))}
}

func isNoAnswer(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTDOWN) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// rootCause strips *url.Error-style wrapping, whose text embeds the
// full request URL (and with it a Plex token).
func rootCause(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// sourceCheckTimeout bounds CheckSource. Generous next to httpTimeout:
// a NAS whose disks spun down can take several seconds to serve the
// first byte, and that's a slow source, not a broken one.
const sourceCheckTimeout = 20 * time.Second

var sourceCheckClient = &http.Client{Timeout: sourceCheckTimeout}

// CheckSource reads the first KiB of src.URL with exactly the
// credential ffmpeg would use — the token in the URL (Plex), basic
// auth in the userinfo (Kodi; net/http sends it), or the -headers
// value from ExtraInputArgs (Jellyfin) — and returns a *SourceError if
// the server won't hand it over. A non-HTTP URL is a local file path
// (KindLocal, or Kodi's local-path rescue), which its backend already
// stat'ed while resolving, so there's nothing more to check here.
func CheckSource(ctx context.Context, kind model.ServerKind, src ResolvedSource) error {
	if !strings.HasPrefix(src.URL, "http://") && !strings.HasPrefix(src.URL, "https://") {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
	if err != nil {
		return &SourceError{Kind: kind, Problem: ProblemOther, cause: err,
			Message: fmt.Sprintf("ClipHanger built an invalid URL for this %s item.", serverLabel(kind))}
	}
	req.Header.Set("Range", "bytes=0-1023")
	for name, value := range headersFromFFmpegArgs(src.ExtraInputArgs) {
		req.Header.Set(name, value)
	}

	resp, err := sourceCheckClient.Do(req)
	if err != nil {
		se := TransportError(kind, err)
		se.OnFile = true
		return se
	}
	defer resp.Body.Close()
	// Drain what we asked for (a server that ignores Range sends the
	// whole file: stop after the first KiB either way).
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))

	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// The file exists and the credential was accepted; it's just
		// smaller than 1 KiB. ffmpeg will say what's wrong with it.
		return nil
	}
	if se := StatusError(kind, resp.StatusCode, "this file"); se != nil {
		se.OnFile = true
		return se
	}
	return nil
}

// headersFromFFmpegArgs pulls the header lines out of a
// `-headers "Name: value\r\n..."` pair — the one shape any backend
// puts in ExtraInputArgs today (Jellyfin's Authorization header).
func headersFromFFmpegArgs(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-headers" {
			continue
		}
		for _, line := range strings.Split(args[i+1], "\r\n") {
			name, value, ok := strings.Cut(line, ":")
			if ok && strings.TrimSpace(name) != "" {
				out[strings.TrimSpace(name)] = strings.TrimSpace(value)
			}
		}
	}
	return out
}

// withProblem records se as the reason h stopped where it did.
func withProblem(h model.ServerHealth, se *SourceError) model.ServerHealth {
	h.Problem = se.Problem
	h.Message = se.Message
	return h
}

// healthStep names which tri-state field of ServerHealth a failed step
// was testing.
type healthStep int

const (
	stepSignIn healthStep = iota
	stepReadFiles
)

// withStepError records a failed health-check step. The step's field
// is set false when the failure is a confirmed answer about that step
// (a refused sign-in for the sign-in step; any failure at all for the
// file-read step), and left nil ("not tested") when the server simply
// didn't answer, or answered with something that neither confirms nor
// refutes a sign-in (a 500 from the library API, say).
func withStepError(h model.ServerHealth, err error, step healthStep) model.ServerHealth {
	se, ok := AsSourceError(err)
	if !ok {
		se = &SourceError{Problem: ProblemOther, Message: Redact(err.Error()), cause: err}
	}
	switch step {
	case stepSignIn:
		if se.Problem == ProblemUnreachable {
			h.Reachable = false
		} else if se.Problem == ProblemSignIn {
			h.SignedIn = model.Bool(false)
		}
	case stepReadFiles:
		// No answer here is still a failed read, not an unreachable
		// server: its API just answered. Typically the storage behind
		// it is asleep, which the message already says.
		h.CanReadFiles = model.Bool(false)
	}
	return withProblem(h, se)
}
