package backend

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sreenathkc/cliphanger/internal/model"
)

const testToken = "SECRET-PLEX-TOKEN"

func TestStatusErrorMapping(t *testing.T) {
	cases := []struct {
		kind    model.ServerKind
		status  int
		problem string
		want    string
	}{
		{model.KindPlex, 503, ProblemSignIn, "Plex refused ClipHanger's sign-in (HTTP 503). It may have expired: open Setup and use Sign in with Plex again."},
		{model.KindPlex, 401, ProblemSignIn, "Plex refused ClipHanger's sign-in (HTTP 401)."},
		{model.KindPlex, 403, ProblemSignIn, "Plex refused ClipHanger's sign-in (HTTP 403)."},
		{model.KindPlex, 404, ProblemNotFound, "Plex can't find this file (HTTP 404). Rescan the library."},
		{model.KindJellyfin, 401, ProblemSignIn, "Jellyfin refused ClipHanger's API key (HTTP 401)."},
		{model.KindJellyfin, 503, ProblemOther, "Jellyfin is temporarily unavailable (HTTP 503)."},
		{model.KindKodi, 401, ProblemOutsideSource, "outside a configured Kodi source"},
		{model.KindKodi, 404, ProblemNotFound, "Kodi can't find this file (HTTP 404). Rescan the library."},
		{model.KindPlex, 500, ProblemOther, "Plex hit an internal error reading this file (HTTP 500)."},
		{model.KindPlex, 418, ProblemOther, "Plex answered HTTP 418"},
	}
	for _, c := range cases {
		se := StatusError(c.kind, c.status, "this file")
		if se == nil {
			t.Fatalf("%s %d: got nil", c.kind, c.status)
		}
		if se.Problem != c.problem {
			t.Errorf("%s %d: problem %q, want %q", c.kind, c.status, se.Problem, c.problem)
		}
		if !strings.Contains(se.Error(), c.want) {
			t.Errorf("%s %d: message %q, want it to contain %q", c.kind, c.status, se.Error(), c.want)
		}
	}
	for _, ok := range []int{200, 206} {
		if se := StatusError(model.KindPlex, ok, "this file"); se != nil {
			t.Errorf("status %d should be readable, got %v", ok, se)
		}
	}
	// Kodi's JSON-RPC answering 401 is a credentials problem, not the
	// VFS "outside a source" one.
	if se := StatusError(model.KindKodi, 401, "the library"); se.Problem != ProblemSignIn {
		t.Errorf("Kodi RPC 401: problem %q, want signin", se.Problem)
	}
}

func TestTransportErrorMapping(t *testing.T) {
	// Connection refused: listen, note the address, close.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	_, err = http.Get("http://" + addr + "/library/parts/1/file.mkv?X-Plex-Token=" + testToken)
	se := TransportError(model.KindPlex, err)
	if se.Problem != ProblemUnreachable {
		t.Fatalf("refused: problem %q (%s)", se.Problem, se.Message)
	}
	if se.Message != "Plex didn't respond. It or its storage may be asleep or offline." {
		t.Errorf("refused: message %q", se.Message)
	}

	// Timeout.
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	if se := TransportError(model.KindJellyfin, ctx.Err()); se.Problem != ProblemUnreachable {
		t.Errorf("timeout: problem %q", se.Problem)
	}
}

func hostPort(t *testing.T, rawURL string) (string, int) {
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	return u.Hostname(), port
}

func TestCheckSourceSendsCredentialAndRange(t *testing.T) {
	var gotRange, gotToken, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		gotToken = r.URL.Query().Get("X-Plex-Token")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, 1024))
	}))
	defer srv.Close()

	err := CheckSource(context.Background(), model.KindPlex, ResolvedSource{URL: srv.URL + "/library/parts/1/file.mkv?X-Plex-Token=" + testToken})
	if err != nil {
		t.Fatalf("206 should pass: %v", err)
	}
	if gotRange != "bytes=0-1023" || gotToken != testToken {
		t.Errorf("range %q token %q", gotRange, gotToken)
	}

	// Jellyfin's credential travels as an ffmpeg -headers argument.
	err = CheckSource(context.Background(), model.KindJellyfin, ResolvedSource{
		URL:            srv.URL + "/Items/abc/Download",
		ExtraInputArgs: []string{"-headers", "Authorization: MediaBrowser Token=jf-key\r\n"},
	})
	if err != nil || gotAuth != "MediaBrowser Token=jf-key" {
		t.Errorf("jellyfin: err %v, auth header %q", err, gotAuth)
	}
}

func TestCheckSourceMapsFailures(t *testing.T) {
	status := 503
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("<html>Service Unavailable</html>"))
	}))
	defer srv.Close()
	src := ResolvedSource{URL: srv.URL + "/library/parts/1/file.mkv?X-Plex-Token=" + testToken}

	err := CheckSource(context.Background(), model.KindPlex, src)
	se, ok := AsSourceError(err)
	if !ok || se.Problem != ProblemSignIn || se.Status != 503 {
		t.Fatalf("503: %#v", err)
	}
	if strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), srv.URL) {
		t.Errorf("message leaks URL or token: %q", err.Error())
	}

	status = 404
	if se, _ := AsSourceError(CheckSource(context.Background(), model.KindPlex, src)); se == nil || se.Problem != ProblemNotFound {
		t.Errorf("404: %#v", se)
	}

	// Local file paths are not HTTP and are never checked here.
	if err := CheckSource(context.Background(), model.KindLocal, ResolvedSource{URL: "/media/Movie.mkv"}); err != nil {
		t.Errorf("local path: %v", err)
	}
}

// fakePlex serves just enough of Plex for CheckHealth: /identity,
// /library/sections, /library/recentlyAdded and one part.
func fakePlex(t *testing.T, sectionsStatus, partStatus int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authed := r.URL.Query().Get("X-Plex-Token") == testToken
		switch {
		case r.URL.Path == "/identity":
			w.WriteHeader(200)
		case r.URL.Path == "/library/sections":
			if !authed {
				w.WriteHeader(401)
				return
			}
			w.WriteHeader(sectionsStatus)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"MediaContainer": map[string]interface{}{
				"Directory": []map[string]string{{"key": "1", "type": "movie"}},
			}})
		case r.URL.Path == "/library/recentlyAdded":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"MediaContainer": map[string]interface{}{
				"Metadata": []interface{}{map[string]interface{}{
					"Media": []interface{}{map[string]interface{}{"Part": []map[string]string{{"key": "/library/parts/9/file.mkv"}}}},
				}},
			}})
		case strings.HasPrefix(r.URL.Path, "/library/parts/"):
			if r.Header.Get("Range") == "" {
				t.Errorf("part read without Range")
			}
			w.WriteHeader(partStatus)
		default:
			w.WriteHeader(404)
		}
	}))
}

func plexServer(t *testing.T, ts *httptest.Server, token string) model.Server {
	host, port := hostPort(t, ts.URL)
	return model.Server{ID: "srv_1", Kind: model.KindPlex, Name: "Test Plex", Host: host, Port: port, PlexToken: token}
}

func TestPlexCheckHealthAllGood(t *testing.T) {
	ts := fakePlex(t, 200, 206)
	defer ts.Close()
	h := NewPlexBackend().CheckHealth(context.Background(), plexServer(t, ts, testToken))
	if !h.OK() || !h.Reachable || h.SignedIn == nil || !*h.SignedIn || h.CanReadFiles == nil || !*h.CanReadFiles {
		t.Fatalf("want all good, got %+v", h)
	}
	if h.CheckedAt.IsZero() || h.Message != "" || h.Problem != "" {
		t.Errorf("unexpected %+v", h)
	}
}

// The 2026-12-16 incident: the library API still answers, but the
// file itself is refused with 503.
func TestPlexCheckHealthStaleTokenOnFiles(t *testing.T) {
	ts := fakePlex(t, 200, 503)
	defer ts.Close()
	h := NewPlexBackend().CheckHealth(context.Background(), plexServer(t, ts, testToken))
	if h.OK() || !h.Reachable || h.SignedIn == nil || !*h.SignedIn || h.CanReadFiles == nil || *h.CanReadFiles {
		t.Fatalf("want signed in but can't read files, got %+v", h)
	}
	if h.Problem != ProblemSignIn || !strings.Contains(h.Message, "Sign in with Plex again") {
		t.Errorf("message: %+v", h)
	}
}

func TestPlexCheckHealthInvalidToken(t *testing.T) {
	ts := fakePlex(t, 200, 206)
	defer ts.Close()
	h := NewPlexBackend().CheckHealth(context.Background(), plexServer(t, ts, "revoked"))
	if h.OK() || !h.Reachable || h.SignedIn == nil || *h.SignedIn || h.CanReadFiles != nil {
		t.Fatalf("want sign-in refused and files untested, got %+v", h)
	}
	if h.Problem != ProblemSignIn || strings.Contains(h.Message, "revoked") {
		t.Errorf("message: %+v", h)
	}
}

func TestPlexCheckHealthUnreachable(t *testing.T) {
	ts := fakePlex(t, 200, 206)
	srv := plexServer(t, ts, testToken)
	ts.Close()
	h := NewPlexBackend().CheckHealth(context.Background(), srv)
	if h.Reachable || h.SignedIn != nil || h.CanReadFiles != nil || h.Problem != ProblemUnreachable {
		t.Fatalf("want unreachable, got %+v", h)
	}
}

func TestServerHealthJSONShape(t *testing.T) {
	h := model.ServerHealth{Reachable: true, SignedIn: model.Bool(true), CanReadFiles: model.Bool(false),
		Problem: ProblemSignIn, Message: "m", CheckedAt: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)}
	pub := model.Server{ID: "srv_1", Kind: model.KindPlex, Name: "N", LastReachable: true, PlexToken: testToken, Health: &h}.Public()
	b, _ := json.Marshal(pub)
	want := `{"serverId":"srv_1","kind":"plex","name":"N","reachable":true,"health":{"reachable":true,"signedIn":true,"canReadFiles":false,"problem":"signin","message":"m","checkedAt":"2026-12-16T09:00:00Z"}}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	// Never checked: no health key at all, existing fields unchanged.
	b, _ = json.Marshal(model.Server{ID: "srv_2", Kind: model.KindKodi, Name: "K"}.Public())
	if string(b) != `{"serverId":"srv_2","kind":"kodi","name":"K","reachable":false}` {
		t.Errorf("unchecked server: %s", b)
	}
}
